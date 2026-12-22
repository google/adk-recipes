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

import {
  type APIRequestContext,
  expect,
  type Locator,
  type Page,
  test,
} from "@playwright/test";
import { trackPageErrors } from "./helpers/mock-stack";
import { waitForMotionToSettle } from "./helpers/motion";

/**
 * The impact of an insight is one number on every page: the cell of a table,
 * the first tile of the page of the insight, and the counts beside it. The
 * expected texts are computed from the answers of the API, so no number of
 * the data set stands in a test.
 */

const DAY_MS = 86_400_000;

interface TotalDay {
  day: string;
  investigations: number;
  share_investigations: number;
  trajectories_scanned: number;
}

interface InsightDetailAnswer {
  insight: {
    status: string;
    first_seen_at?: string | null;
    created_at?: string | null;
    daily?: Array<{
      day: string;
      trajectory_count: number;
      estimated_trajectory_count?: number | null;
    }>;
  };
  daily_totals: { end_day: string; days: TotalDay[] };
}

/** The counts of one insight on a set of days. */
interface Counts {
  /** Null when the insight did not exist on the days, or nothing was
   *  scanned on them. */
  share: number | null;
  estimated: number;
  scanned: number;
  reviewed: number;
  /** The result days the insight lived, when they are fewer than the days
   *  of the window. */
  measuredDays: number | null;
}

interface Figures {
  now: Counts;
  /** Null when the days before have no estimate. */
  before: Counts | null;
  period: Counts;
  isNew: boolean;
}

const formatCount = (value: number) => value.toLocaleString("en-US");

/** A share as the pages print it. */
function formatShare(share: number): string {
  const percent = Math.min(share, 1) * 100;
  if (percent <= 0) return "0%";
  if (percent < 0.1) return "<0.1%";
  const oneDecimal = percent.toFixed(1);
  return Number(oneDecimal) < 10 ? `${oneDecimal}%` : `${Math.round(percent)}%`;
}

function shiftDay(day: string, offset: number): string {
  return new Date(Date.parse(`${day}T00:00:00Z`) + offset * DAY_MS)
    .toISOString()
    .slice(0, 10);
}

/** Computes what the pages must print for one insight, from its answer. */
function computeFigures(answer: InsightDetailAnswer): Figures {
  const { end_day: endDay } = answer.daily_totals;
  const days = answer.daily_totals.days
    .filter((day) => day.investigations > 0 && day.day <= endDay)
    .sort((a, b) => a.day.localeCompare(b.day));
  const nowStart = shiftDay(endDay, -2);
  const firstDay = (
    answer.insight.first_seen_at ??
    answer.insight.created_at ??
    ""
  ).slice(0, 10);
  const points = new Map(
    (answer.insight.daily ?? []).map((point) => [point.day, point]),
  );
  const count = (window: TotalDay[], fromFirstDay: boolean): Counts => {
    const lived = fromFirstDay
      ? window.filter((day) => day.day >= firstDay)
      : window;
    const counted = lived.filter((day) => day.share_investigations > 0);
    let estimated = 0;
    let reviewed = 0;
    for (const day of counted) {
      estimated += points.get(day.day)?.estimated_trajectory_count ?? 0;
      reviewed += points.get(day.day)?.trajectory_count ?? 0;
    }
    const scanned = counted.reduce(
      (sum, day) => sum + day.trajectories_scanned,
      0,
    );
    return {
      share: lived.length > 0 && scanned > 0 ? estimated / scanned : null,
      estimated,
      scanned,
      reviewed,
      measuredDays: lived.length < window.length ? lived.length : null,
    };
  };
  const nowDays = days.filter((day) => day.day >= nowStart);
  expect(
    nowDays.some((day) => day.share_investigations > 0),
    "the stack has a scheduled result with an estimate in the last three days",
  ).toBe(true);
  const beforeDays = days.filter(
    (day) => day.day >= shiftDay(nowStart, -14) && day.day < nowStart,
  );
  return {
    now: count(nowDays, true),
    before: beforeDays.some((day) => day.share_investigations > 0)
      ? count(beforeDays, true)
      : null,
    period: count(days, false),
    isNew:
      ["NEW", "RECURRING"].includes(answer.insight.status) &&
      firstDay >= nowStart,
  };
}

/** An estimate as a whole number; the reviewed count when it rounds to
 *  zero while trajectories were reviewed. */
function roundEstimate(counts: Counts): number {
  const rounded = Math.round(counts.estimated);
  return rounded === 0 && counts.reviewed > 0 ? counts.reviewed : rounded;
}

/** The percent a share is printed as, as a number. */
function readPrintedPercent(share: number): number {
  const text = formatShare(share);
  return text.startsWith("<") ? 0 : Number.parseFloat(text);
}

/** The text of the merged change slot (empty for New, which already has a pill badge), and its status key. */
function describeChange(figures: Figures): {
  text: string;
  key: string | null;
} {
  if (figures.isNew) return { text: "", key: null };
  const before = figures.before?.share ?? null;
  if (before === null || figures.now.share === null) {
    return { text: "", key: null };
  }
  const points =
    Math.round(
      (readPrintedPercent(figures.now.share) - readPrintedPercent(before)) * 10,
    ) / 10;
  if (Math.abs(points) < 0.3) return { text: "Steady", key: "steady" };
  const size = Math.abs(points);
  return {
    text: `${size < 10 ? size.toFixed(1) : Math.round(size)} pts`,
    key: points > 0 ? "up" : "down",
  };
}

async function fetchFigures(
  request: APIRequestContext,
  id: string,
): Promise<Figures> {
  const response = await request.get(
    `/api/insights/${encodeURIComponent(id)}?dailyDays=31&dailyTrigger=ambient`,
  );
  expect(response.ok()).toBeTruthy();
  return computeFigures((await response.json()) as InsightDetailAnswer);
}

interface ShownRow {
  id: string;
  /** The printed share of the first number cell. */
  primary: string;
  /** The merged delta (Now) or second number cell (Last 31 days). */
  secondary: string;
  secondaryKey: string | null;
}

/** Reads the rows of a table of insights as a reader sees them. */
async function readRows(table: Locator): Promise<ShownRow[]> {
  return table.locator("tr.data-row").evaluateAll((rows) =>
    rows.map((row) => {
      const clean = (text: string | null | undefined) =>
        (text ?? "").replace(/\s+/g, " ").trim();
      const cells = row.querySelectorAll("td.num-col");
      const impactCell = cells[0]?.querySelector(".impact-cell");
      if (impactCell) {
        const trend = impactCell.getAttribute("data-trend");
        const arrow = impactCell.querySelector(".impact-arrow");
        const arrowLabel = clean(arrow?.getAttribute("aria-label"));
        return {
          id:
            row.querySelector("a.row-link")?.getAttribute("data-insight-id") ??
            "",
          primary: clean(impactCell.querySelector(".impact-pct")?.textContent),
          secondary:
            trend === "steady"
              ? "Steady"
              : arrowLabel.replace(/^(Up|Down)\s+/, ""),
          secondaryKey:
            trend === "up" || trend === "down" || trend === "steady"
              ? trend
              : null,
        };
      }
      return {
        id:
          row.querySelector("a.row-link")?.getAttribute("data-insight-id") ??
          "",
        primary: clean(cells[0]?.textContent),
        secondary: clean(cells[1]?.textContent),
        secondaryKey: null,
      };
    }),
  );
}

/** The label, the value and the detail line of each tile of the strip. */
async function readTiles(page: Page): Promise<string[][]> {
  const strip = page
    .getByRole("main")
    .getByRole("group", { name: "Impact of this insight" });
  await expect(strip).toBeVisible();
  return strip
    .locator(".tile")
    .evaluateAll((tiles) =>
      tiles.map((tile) =>
        [".label", ".value", ".detail"].map((part) =>
          (tile.querySelector(part)?.textContent ?? "")
            .replace(/\s+/g, " ")
            .trim(),
        ),
      ),
    );
}

test("A table of insights prints the impact with the trajectories behind it and its change, on Insights and on the Overview", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });

  for (const url of ["/insights", "/"]) {
    await page.goto(url);
    const main = page.getByRole("main");
    const host = main.locator("aqua-insights-table");
    const firstTable = host.locator("table").first();
    await expect(host.locator("tr.data-row").first()).toBeVisible();

    // Single clean Impact column; date range, the days before and definitions live
    // inside the Impact column header hover card (no caption line or (i) button).
    const headers = firstTable.locator("thead th.num-col");
    await expect(headers).toHaveCount(1);
    await expect(headers.nth(0).locator(".head-word")).toHaveText("Impact");
    await expect(main.locator(".unit-line")).toHaveCount(0);
    await headers.nth(0).hover();
    const headerCard = page.locator('[role="tooltip"].aqua-datatip-card');
    await expect(headerCard).toBeVisible();
    await expect(headerCard).toContainText(
      "Estimated share of all trajectories",
    );
    await expect(headerCard).toContainText("Before");
    await page.keyboard.press("Escape");

    // Age and Impact headers align flush-right (<= 1px) with their cells.
    const aligned = await firstTable.evaluate((el) => {
      const rightOf = (node: Element | null) => {
        if (!node) return null;
        const r = document.createRange();
        r.selectNodeContents(node);
        return Math.round(r.getBoundingClientRect().right);
      };
      const ageTh = rightOf(el.querySelector("thead th.age-col"));
      const ageTd = Math.round(
        el.querySelector("tbody td.age-col .age-text")?.getBoundingClientRect()
          .right ?? 0,
      );
      const impTh = rightOf(el.querySelector("thead th.num-col .head-word"));
      const impTd = Math.round(
        el
          .querySelector("tbody td.num-col .impact-cell")
          ?.getBoundingClientRect().right ?? 0,
      );
      return {
        ageDiff: Math.abs((ageTh ?? 0) - ageTd),
        impDiff: Math.abs((impTh ?? 0) - impTd),
      };
    });
    expect(aligned.ageDiff, `Age alignment on ${url}`).toBeLessThanOrEqual(1);
    expect(aligned.impDiff, `Impact alignment on ${url}`).toBeLessThanOrEqual(
      1,
    );

    const rows = (await readRows(host)).slice(0, 5);
    expect(rows.length).toBeGreaterThan(0);
    for (const row of rows) {
      const figures = await fetchFigures(request, row.id);
      const where = `${row.id} on ${url}`;
      expect(figures.now.share, where).not.toBeNull();
      expect(row.primary, `impact of ${where}`).toBe(
        formatShare(figures.now.share ?? 0),
      );
      const change = describeChange(figures);
      expect(row.secondary, `change of ${where}`).toBe(change.text);
      expect(row.secondaryKey, `direction of ${where}`).toBe(change.key);
    }
    // Single-line rows: no sub-line under percentages and no shorthand.
    await expect(host.locator(".sub-line")).toHaveCount(0);
    await expect(host).not.toContainText(/~|convs|est\./);
  }

  errors.assertClean();
});

test("The period switch of Insights measures the last 31 days, sorts by them, and keeps the share now beside them", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/insights");
  const main = page.getByRole("main");
  const host = main.locator("aqua-insights-table");
  const firstTable = host.locator("table").first();
  await expect(host.locator("tr.data-row").first()).toBeVisible();
  const nowOrder = (await readRows(host)).map((row) => row.id);

  const period = main.getByRole("radiogroup", { name: "Period" });
  await expect(period.getByRole("radio")).toHaveText(["Now", "Last 31 days"]);
  await expect(period.getByRole("radio", { name: "Now" })).toBeChecked();
  await period.getByRole("radio", { name: "Last 31 days" }).click();
  await expect(page).toHaveURL(/[?&]period=31d(&|$)/);
  await expect(
    period.getByRole("radio", { name: "Last 31 days" }),
  ).toBeChecked();
  const headers = firstTable.locator("thead th.num-col");
  await expect(headers.nth(0).locator(".head-word")).toContainText("Impact");
  await expect(headers.nth(1).locator(".head-word")).toHaveText("Now");
  await headers.nth(0).hover();
  await expect(
    page.locator('[role="tooltip"].aqua-datatip-card'),
  ).toContainText("Impact (last 31 days)");
  await page.keyboard.press("Escape");

  const rows = await readRows(host);
  expect(rows.map((row) => row.id).sort()).toEqual([...nowOrder].sort());
  const figures = new Map<string, Figures>();
  for (const row of rows) {
    figures.set(row.id, await fetchFigures(request, row.id));
  }
  for (const row of rows) {
    const { now, period: whole } = figures.get(row.id) as Figures;
    // Every insight has the denominator of the whole period, single-line.
    expect(row.primary, `impact of ${row.id} over the period`).toBe(
      formatShare(whole.estimated / whole.scanned),
    );
    // The share now is plain text.
    expect(row.secondaryKey).toBeNull();
    expect(row.secondary).toBe(formatShare(now.share ?? 0));
  }
  // Inside each group the rows stand by the estimate of the period.
  for (const isNew of [true, false]) {
    const estimates = rows
      .filter((row) => figures.get(row.id)?.isNew === isNew)
      .map((row) => figures.get(row.id)?.period.estimated ?? 0);
    expect(estimates).toEqual([...estimates].sort((a, b) => b - a));
  }

  // The address opens the period, and "Now" takes the parameter away.
  await page.reload();
  await expect(
    period.getByRole("radio", { name: "Last 31 days" }),
  ).toBeChecked();
  await period.getByRole("radio", { name: "Now" }).click();
  await expect(page).not.toHaveURL(/period=/);
  await expect(headers).toHaveCount(1);
  expect((await readRows(host)).map((row) => row.id)).toEqual(nowOrder);

  errors.assertClean();
});

test("The page of an insight shows the impact of its row with the trajectories behind it, the last 31 days, and a chart readout that repeats neither", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/insights");
  const main = page.getByRole("main");
  const host = main.locator("aqua-insights-table");
  await expect(host.locator("tr.data-row").first()).toBeVisible();
  const firstTable = host.locator("table").first();
  await firstTable.locator("thead th.num-col").hover();
  const headerTip = page.locator('[role="tooltip"].aqua-datatip-card');
  await expect(headerTip).toBeVisible();
  const nowRange = (await headerTip.locator(".dt-value").innerText()).trim();
  await page.keyboard.press("Escape");
  expect(nowRange).toBeTruthy();
  const rows = (await readRows(host)).slice(0, 3);
  expect(rows.length).toBe(3);

  for (const row of rows) {
    const figures = await fetchFigures(request, row.id);
    await page.goto(`/insights/${encodeURIComponent(row.id)}`);
    const [impact, period] = await readTiles(page);

    // Tile 1: the share of the row, its days in the label, and the counts
    // behind it in the three cases of the rule.
    expect(impact?.[0]).toMatch(/^Impact \(.+\)$/);
    expect(impact?.[1], `impact of ${row.id}`).toBe(
      formatShare(figures.now.share ?? 0),
    );
    expect(row.primary.startsWith(`${impact?.[1]}`)).toBe(true);
    const estimated = roundEstimate(figures.now);
    const all = `of all ${formatCount(figures.now.scanned)} trajectories`;
    const seen = `${formatCount(figures.now.reviewed)} seen in sample`;
    const counts =
      estimated === 0 && figures.now.reviewed === 0
        ? `0 ${all}`
        : estimated === figures.now.reviewed
          ? `${seen} ${all}`
          : `estimated ${formatCount(estimated)} ${all} (${seen})`;
    expect(impact?.[2].startsWith(counts), `${impact?.[2]}`).toBe(true);
    // The direction of the change is the status of the row.
    const change = describeChange(figures);
    const status = main
      .getByRole("group", { name: "Impact of this insight" })
      .locator(".tile")
      .first()
      .locator("aqua-status-display .status");
    if (change.key === "up" || change.key === "down") {
      await expect(status).toHaveAttribute("data-key", change.key);
      await expect(status).toHaveText(change.text);
    } else {
      await expect(status).toHaveCount(0);
    }

    // Tile 2: the share the table over 31 days prints, with the estimate of
    // the whole period in its detail.
    expect(period?.[0]).toBe("Impact (last 31 days)");
    expect(period?.[1]).toBe(
      formatShare(figures.period.estimated / figures.period.scanned),
    );
    if (roundEstimate(figures.period) > 0) {
      // An estimate equal to the count in the sample is a count of the
      // sample, as in the first tile.
      const all = `all ${formatCount(figures.period.scanned)} trajectories`;
      expect(period?.[2]).toContain(
        roundEstimate(figures.period) === figures.period.reviewed
          ? `seen in sample of ${all}`
          : `estimated ${formatCount(roundEstimate(figures.period))} of ${all}`,
      );
    }

    // The strip stands between the header and "Diagnosis", and the header
    // line then has no count.
    const subtitle = (await main.locator(".subtitle").first().innerText())
      .replace(/\s+/g, " ")
      .trim();
    expect(subtitle).toMatch(/first seen /);
    expect(subtitle).not.toMatch(/seen in sample|estimated|\d{3}/);
    const order = await main.evaluate((root) => {
      const strip = root.querySelector("aqua-kpi-strip") as HTMLElement;
      const diagnosis = [...root.querySelectorAll("h2")].find(
        (heading) => heading.textContent?.trim() === "Diagnosis",
      ) as HTMLElement;
      return strip.getBoundingClientRect().bottom <=
        diagnosis.getBoundingClientRect().top
        ? "strip first"
        : "diagnosis first";
    });
    expect(order).toBe("strip first");

    // The chart: its name, and at rest the highest day and the days the
    // insight was seen on, not the days and the share of the first tile.
    await expect(
      main.getByRole("heading", { level: 2, name: "Impact per day" }),
    ).toBeVisible();
    const readout = (
      await main
        .locator("aqua-bars-per-day-chart .aqua-chart-readout")
        .innerText()
    )
      .replace(/\s+/g, " ")
      .trim();
    expect(readout).toMatch(
      /^Highest .+% on [A-Z][a-z]{2} \d{1,2} Days seen \d+ of \d+ days$/,
    );
    expect(readout).not.toContain(nowRange);
  }

  errors.assertClean();
});

test("A resolved insight has no strip and keeps its counts in the header line", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  const listResponse = await request.get(
    "/api/insights?status=RESOLVED&pageSize=1",
  );
  expect(listResponse.ok()).toBeTruthy();
  const id = (
    (await listResponse.json()) as { insights: { insight_id: string }[] }
  ).insights[0]?.insight_id;
  expect(id, "the data set has a resolved insight").toBeTruthy();

  await page.goto(`/insights/${encodeURIComponent(id ?? "")}`);
  const main = page.getByRole("main");
  await expect(
    main.getByRole("heading", { level: 2, name: "Diagnosis" }),
  ).toBeVisible();
  await expect(main.locator("aqua-kpi-strip")).toHaveCount(0);
  await expect(main.locator(".subtitle").first()).toContainText(
    /trajector(?:y|ies) seen in sample/,
  );

  errors.assertClean();
});

test("The tables that name the impact fit their region on a phone and beside the open navigation", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  const listResponse = await request.get(
    "/api/investigations?status=done&pageSize=25",
  );
  expect(listResponse.ok()).toBeTruthy();
  const investigationId = (
    (await listResponse.json()) as {
      investigations: {
        investigation_id: string;
        counters?: {
          insights_created?: number;
          insights_recurring?: number;
        } | null;
      }[];
    }
  ).investigations.find(
    (item) =>
      (item.counters?.insights_created ?? 0) +
        (item.counters?.insights_recurring ?? 0) >
      0,
  )?.investigation_id;
  expect(investigationId).toBeTruthy();

  for (const [width, railOpen] of [
    [390, false],
    [1024, true],
  ] as const) {
    for (const [url, tableSelector, word] of [
      ["/insights", "aqua-insights-table table", "Impact"],
      ["/insights?period=31d", "aqua-insights-table table", "Impact"],
      ["/", "aqua-insights-table table", "Impact"],
      [
        `/investigations/${investigationId}`,
        'table[aria-label="Insights seen in this investigation"]',
        "Impact",
      ],
    ] as const) {
      await page.setViewportSize({ width, height: 900 });
      await page.goto(url);
      await page.evaluate((open) => {
        localStorage.setItem("aqua.rail.expanded", open ? "1" : "0");
      }, railOpen);
      await page.reload();
      const table = page.getByRole("main").locator(tableSelector).first();
      await expect(table.locator("tbody tr").first()).toBeVisible();
      await waitForMotionToSettle(page);
      const measured = await table.evaluate((element, headerWord) => {
        const region = element.parentElement as HTMLElement;
        const header = [...element.querySelectorAll("thead th")].find((th) =>
          (th.textContent ?? "").replace(/\s+/g, " ").includes(headerWord),
        );
        // The word of a header: the cell around it has its padding too.
        const wordLine =
          header?.querySelector(".head-word") ??
          header?.querySelector(".aqua-tip-trigger") ??
          header;
        return {
          tableWidth: region.scrollWidth,
          regionWidth: region.clientWidth,
          hasHeader: header !== undefined,
          // The word and its help button stand on one line.
          wordHeight: wordLine?.getBoundingClientRect().height ?? 0,
          lineHeight: wordLine
            ? Number.parseFloat(getComputedStyle(wordLine).lineHeight)
            : 0,
          isTwoLineHeader:
            header !== undefined &&
            getComputedStyle(header).whiteSpace === "normal",
        };
      }, word);
      const where = `${url} at ${width}px, navigation ${railOpen ? "open" : "closed"}`;
      expect(measured.hasHeader, `header "${word}" on ${where}`).toBe(true);
      expect(
        measured.tableWidth,
        `table width on ${where}`,
      ).toBeLessThanOrEqual(measured.regionWidth);
      if (!measured.isTwoLineHeader) {
        expect(measured.wordHeight, `header line on ${where}`).toBeLessThan(
          measured.lineHeight * 1.9,
        );
      }
    }
  }

  errors.assertClean();
});

test("On a phone the single-line Insights table hides Sub-agent and Age, fits without horizontal overflow, and keeps the toolbar readable", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/insights");
  const table = page
    .getByRole("main")
    .locator("aqua-insights-table table")
    .first();
  await expect(table.locator("tr.data-row").first()).toBeVisible();
  await waitForMotionToSettle(page);

  const measured = await table.evaluate((element) => {
    const region = element.parentElement as HTMLElement;
    const agentTh = element.querySelector("th.agent-col") as HTMLElement | null;
    const ageTh = element.querySelector("th.age-col") as HTMLElement | null;
    return {
      overflow: region.scrollWidth - region.clientWidth,
      agentHidden: !agentTh || getComputedStyle(agentTh).display === "none",
      ageHidden: !ageTh || getComputedStyle(ageTh).display === "none",
    };
  });
  expect(measured).toEqual({ overflow: 0, agentHidden: true, ageHidden: true });

  // The switch of the period fits the toolbar, with its label beside it.
  const toolbar = await page
    .getByRole("main")
    .locator(".aqua-toolbar-start")
    .evaluate((element) => {
      const group = element.querySelector(
        '[role="radiogroup"][aria-label="Period"]',
      ) as HTMLElement;
      const label = group.previousElementSibling as HTMLElement;
      return {
        overflow: element.scrollWidth - element.clientWidth,
        labelOnTheLine:
          Math.abs(
            label.getBoundingClientRect().top +
              label.getBoundingClientRect().height / 2 -
              (group.getBoundingClientRect().top +
                group.getBoundingClientRect().height / 2),
          ) <= 2,
      };
    });
  expect(toolbar).toEqual({ overflow: 0, labelOnTheLine: true });

  errors.assertClean();
});

test("Clicking Insight, Sub-agent, Age, and Impact headers sorts rows across group cards and preserves flush-right alignment", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/insights");
  const main = page.getByRole("main");
  const host = main.locator("aqua-insights-table");
  const tables = host.locator("table");
  await expect(tables.first().locator("tr.data-row").first()).toBeVisible();
  const cardCount = await tables.count();
  expect(cardCount).toBeGreaterThanOrEqual(1);

  // Default active sort is Impact descending on every group card.
  for (let i = 0; i < cardCount; i += 1) {
    await expect(tables.nth(i).locator("thead th.num-col")).toHaveAttribute(
      "aria-sort",
      "descending",
    );
  }

  // Click Insight header -> alphabetical ascending within each group card.
  await tables
    .first()
    .locator("thead th.insight-col .mat-sort-header-container")
    .click();
  for (let i = 0; i < cardCount; i += 1) {
    await expect(tables.nth(i).locator("thead th.insight-col")).toHaveAttribute(
      "aria-sort",
      "ascending",
    );
    const labels = await tables
      .nth(i)
      .locator("tbody tr.data-row a.row-link")
      .allInnerTexts();
    const expected = [...labels].sort((a, b) =>
      a.localeCompare(b, undefined, { sensitivity: "base", numeric: true }),
    );
    expect(labels).toEqual(expected);
  }

  // Click Age header -> descending (oldest first), as every column of
  // numbers starts, then click again -> ascending (newest first).
  const ageHeader = tables
    .first()
    .locator("thead th.age-col .mat-sort-header-container");
  await ageHeader.click();
  await expect(tables.first().locator("thead th.age-col")).toHaveAttribute(
    "aria-sort",
    "descending",
  );
  await ageHeader.click();
  await expect(tables.first().locator("thead th.age-col")).toHaveAttribute(
    "aria-sort",
    "ascending",
  );

  // Click Sub-agent header -> alphabetical ascending within each group card.
  await tables
    .first()
    .locator("thead th.agent-col .mat-sort-header-container")
    .click();
  await expect(tables.first().locator("thead th.agent-col")).toHaveAttribute(
    "aria-sort",
    "ascending",
  );
  const lastTable = tables.last();
  const agents = await lastTable
    .locator("tbody tr.data-row td.agent-col")
    .allInnerTexts();
  expect(agents).toEqual(
    [...agents].sort((a, b) =>
      a.localeCompare(b, undefined, { sensitivity: "base", numeric: true }),
    ),
  );

  // Right-aligned Age and Impact headers stay flush (<= 1px) with their cells.
  const aligned = await tables.first().evaluate((el) => {
    const rightOf = (node: Element | null) => {
      if (!node) return null;
      const r = document.createRange();
      r.selectNodeContents(node);
      return Math.round(r.getBoundingClientRect().right);
    };
    const ageTh = rightOf(
      el.querySelector("thead th.age-col .mat-sort-header-content"),
    );
    const ageTd = Math.round(
      el.querySelector("tbody td.age-col .age-text")?.getBoundingClientRect()
        .right ?? 0,
    );
    const impTh = rightOf(el.querySelector("thead th.num-col .head-word"));
    const impTd = Math.round(
      el.querySelector("tbody td.num-col .impact-cell")?.getBoundingClientRect()
        .right ?? 0,
    );
    return {
      ageDiff: Math.abs((ageTh ?? 0) - ageTd),
      impDiff: Math.abs((impTh ?? 0) - impTd),
    };
  });
  expect(aligned.ageDiff).toBeLessThanOrEqual(1);
  expect(aligned.impDiff).toBeLessThanOrEqual(1);

  errors.assertClean();
});

test("Insights shows inline Chat and Dismiss icons when space permits, collapses to More actions when narrow, and explains concepts via help tips and datatips", async ({
  page,
}) => {
  const errors = trackPageErrors(page);

  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/insights");
  const main = page.getByRole("main");
  await expect(main.locator("tr.data-row").first()).toBeVisible();

  // 1. Page heading "Insights" and group headings reveal hover/click datatips with no (i) buttons.
  const insightsTitleTip = main.locator("h1 .aqua-tip-trigger");
  await expect(insightsTitleTip).toBeVisible();
  await insightsTitleTip.click();
  const datatipCard = page.locator('[role="tooltip"].aqua-datatip-card');
  await expect(datatipCard).toBeVisible();
  await expect(datatipCard).toContainText("New and recurring");
  await expect(datatipCard).toContainText("Occurrences and counts");
  await page.keyboard.press("Escape");
  await expect(datatipCard).toHaveCount(0);

  const recurringHeadingTip = main.locator(".group-heading .aqua-tip-trigger", {
    hasText: "Recurring",
  });
  await expect(recurringHeadingTip).toBeVisible();
  await recurringHeadingTip.click();
  await expect(datatipCard).toBeVisible();
  await expect(datatipCard).toContainText("Recurring insights");
  await page.keyboard.press("Escape");
  await expect(datatipCard).toHaveCount(0);

  // 2. Hovering column headers reveals structured column datatips.
  const firstTable = main.locator("aqua-insights-table table").first();
  await firstTable.locator("thead th.num-col").hover();
  const headerTip = page.locator('[role="tooltip"].aqua-datatip-card');
  await expect(headerTip).toBeVisible();
  await expect(headerTip).toContainText("Impact");
  await expect(headerTip).toContainText("Before");
  await page.keyboard.press("Escape");

  // 3. Hovering an insight link reveals its structured datatip with All-time history & Timeline.
  const firstRecurringLink = main
    .locator(".group-section")
    .last()
    .locator("tr.data-row a.row-link")
    .first();
  await firstRecurringLink.hover();
  const rowTip = page.locator('[role="tooltip"].aqua-datatip-card');
  await expect(rowTip).toBeVisible();
  await expect(rowTip).toContainText("Recurring");
  await expect(rowTip).toContainText("All-time history");
  await expect(rowTip).toContainText("Occurrences");

  // Hovering an Impact cell reveals Change vs before and Trajectories groups.
  const firstRecurringImpact = main
    .locator(".group-section")
    .last()
    .locator("tr.data-row td.num-col .impact-cell")
    .first();
  await firstRecurringImpact.hover();
  await expect(rowTip).toBeVisible();
  await expect(rowTip).toContainText("Change vs before");
  await expect(rowTip).toContainText("All trajectories");

  // 4. On wide desktop (>= 820px table width), inline Chat & Dismiss icons show and overflow menu hides.
  const firstRow = main.locator("tr.data-row").first();
  await expect(
    firstRow.locator('button[aria-label^="Diagnose in chat:"]'),
  ).toBeVisible();
  await expect(
    firstRow.locator('button[aria-label^="Dismiss insight:"]'),
  ).toBeVisible();
  await expect(
    firstRow.locator('button[aria-label^="More actions:"]'),
  ).toBeHidden();

  // 4. On narrow viewports (< 820px table width), inline icons collapse into the More actions menu.
  await page.setViewportSize({ width: 768, height: 900 });
  await expect(
    firstRow.locator('button[aria-label^="Diagnose in chat:"]'),
  ).toBeHidden();
  await expect(
    firstRow.locator('button[aria-label^="Dismiss insight:"]'),
  ).toBeHidden();
  const overflowBtn = firstRow.locator('button[aria-label^="More actions:"]');
  await expect(overflowBtn).toBeVisible();
  await overflowBtn.click();
  await expect(
    page.getByRole("menuitem", { name: /Diagnose in chat/i }),
  ).toBeVisible();
  await expect(
    page.getByRole("menuitem", { name: /Dismiss insight/i }),
  ).toBeVisible();
  await page.keyboard.press("Escape");

  errors.assertClean();
});

test("Overview What is failing now table matches Insights 1-to-1 in columns, widths, row height, and responsive row actions", async ({
  page,
}) => {
  const errors = trackPageErrors(page);

  const measureTable = async (url: string, width: number) => {
    await page.setViewportSize({ width, height: 900 });
    await page.goto(url);
    const table = page
      .getByRole("main")
      .locator("aqua-insights-table table")
      .first();
    await expect(table.locator("tr.data-row").first()).toBeVisible();
    await waitForMotionToSettle(page);
    return table.evaluate((el) => {
      const headers = [...el.querySelectorAll("thead th")]
        .filter((th) => getComputedStyle(th).display !== "none")
        .map((th) => ({
          label: (th.textContent ?? "").replace(/\s+/g, " ").trim(),
          width: Math.round(th.getBoundingClientRect().width),
        }));
      const firstRow = el.querySelector("tr.data-row") as HTMLElement;
      const chatBtn = firstRow.querySelector<HTMLElement>(
        'button[aria-label^="Diagnose in chat:"]',
      );
      const dismissBtn = firstRow.querySelector<HTMLElement>(
        'button[aria-label^="Dismiss insight:"]',
      );
      const moreBtn = firstRow.querySelector<HTMLElement>(
        'button[aria-label^="More actions:"]',
      );
      const isVisible = (node: HTMLElement | null) =>
        node !== null && node.getBoundingClientRect().width > 0;
      return {
        headers,
        rowHeight: Math.round(firstRow.getBoundingClientRect().height),
        chatVisible: isVisible(chatBtn),
        dismissVisible: isVisible(dismissBtn),
        moreVisible: isVisible(moreBtn),
      };
    });
  };

  for (const width of [1440, 768]) {
    const overview = await measureTable("/", width);
    const insights = await measureTable("/insights", width);

    expect(
      overview.headers.map((h) => h.label),
      `header labels at ${width}px`,
    ).toEqual(insights.headers.map((h) => h.label));
    for (let i = 0; i < overview.headers.length; i++) {
      const diff = Math.abs(
        (overview.headers[i]?.width ?? 0) - (insights.headers[i]?.width ?? 0),
      );
      expect(
        diff,
        `column "${overview.headers[i]?.label}" width parity at ${width}px`,
      ).toBeLessThanOrEqual(2);
    }
    expect(
      Math.abs(overview.rowHeight - insights.rowHeight),
      `row height parity at ${width}px`,
    ).toBeLessThanOrEqual(2);

    if (width >= 1024) {
      expect(overview.chatVisible).toBe(true);
      expect(overview.dismissVisible).toBe(true);
      expect(overview.moreVisible).toBe(false);
    } else {
      expect(overview.chatVisible).toBe(false);
      expect(overview.dismissVisible).toBe(false);
      expect(overview.moreVisible).toBe(true);
    }
    expect(overview.chatVisible).toBe(insights.chatVisible);
    expect(overview.dismissVisible).toBe(insights.dismissVisible);
    expect(overview.moreVisible).toBe(insights.moreVisible);
  }

  errors.assertClean();
});
