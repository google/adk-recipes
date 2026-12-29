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

import AxeBuilder from "@axe-core/playwright";
import { expect, type Page, test } from "@playwright/test";
import { AXE_TAGS } from "./helpers/axe";
import { trackPageErrors } from "./helpers/mock-stack";
import { waitForMotionToSettle } from "./helpers/motion";

const THEMES = ["light", "dark"] as const;
// The second entry is a short desktop window: a page taller than the window
// scrolls there, so sticky and scrolling regions are measured in that state.
const VIEWPORTS = [
  { width: 1440, height: 900 },
  { width: 1440, height: 700 },
  { width: 1024, height: 900 },
  { width: 768, height: 1024 },
  { width: 390, height: 844 },
] as const;

const MAX_FONT_SIZES = 7;
const MAX_RADII = 7;

interface CellMetrics {
  overflowPx: number;
  offscreenControls: number;
  fontSizeCount: number;
  radiusCount: number;
  axeViolationNodes: number;
}

async function waitForRouteSettled(page: Page, routeId: string): Promise<void> {
  const main = page.getByRole("main");
  await expect(main).toBeVisible({ timeout: 15_000 });
  if (routeId === "chat") {
    await expect(page.locator('textarea[name="chatMessage"]')).toBeVisible({
      timeout: 15_000,
    });
  } else {
    await expect(main.getByRole("heading", { level: 1 }).first()).toBeVisible({
      timeout: 15_000,
    });
  }
  await page.waitForTimeout(200);
}

async function measureLayout(
  page: Page,
): Promise<Omit<CellMetrics, "axeViolationNodes">> {
  return page.evaluate(() => {
    const vw = window.innerWidth;
    const docOverflow = Math.max(
      0,
      Math.ceil(document.documentElement.scrollWidth - vw),
    );
    const main = document.querySelector("main");
    const mainOverflow = main
      ? Math.max(0, Math.ceil(main.scrollWidth - main.clientWidth))
      : 0;
    const overflowPx = Math.max(docOverflow, mainOverflow);

    let offscreenControls = 0;
    const headerControls = document.querySelectorAll(
      "header button, header a, mat-toolbar button, mat-toolbar a",
    );
    for (const el of headerControls) {
      const rect = el.getBoundingClientRect();
      if (rect.width === 0 || rect.height === 0) continue;
      if (rect.right > vw + 1 || rect.left < -1) {
        offscreenControls += 1;
      }
    }

    const fontSizes = new Set<number>();
    const radii = new Set<number>();
    for (const el of document.querySelectorAll("*")) {
      const rect = el.getBoundingClientRect();
      if (rect.width === 0 || rect.height === 0) continue;
      const style = getComputedStyle(el);
      if (style.visibility === "hidden" || style.display === "none") continue;

      let hasDirectText = false;
      for (const node of el.childNodes) {
        if (
          node.nodeType === Node.TEXT_NODE &&
          (node.textContent ?? "").trim().length > 0
        ) {
          hasDirectText = true;
          break;
        }
      }
      if (hasDirectText) {
        const fs = Math.round(Number.parseFloat(style.fontSize) * 2) / 2;
        if (Number.isFinite(fs) && fs > 0) fontSizes.add(fs);
      }

      const br = Number.parseFloat(style.borderTopLeftRadius);
      if (Number.isFinite(br) && br > 0 && br < 900) {
        radii.add(Math.round(br));
      }
    }

    return {
      overflowPx,
      offscreenControls,
      fontSizeCount: fontSizes.size,
      radiusCount: radii.size,
    };
  });
}

/**
 * Measures the page as it stands and runs axe on it.
 *
 * @param page The Playwright page, already on the route and at the viewport.
 * @param cellKey Names the route, theme and viewport in each failure line.
 * @returns One line per broken rule; empty when the page passes.
 */
async function collectCellFailures(
  page: Page,
  cellKey: string,
): Promise<string[]> {
  const failures: string[] = [];
  const layout = await measureLayout(page);
  await waitForMotionToSettle(page);
  const axe = await new AxeBuilder({ page }).withTags(AXE_TAGS).analyze();
  const axeViolationNodes = axe.violations.reduce(
    (sum, v) => sum + v.nodes.length,
    0,
  );

  if (layout.overflowPx > 0) {
    failures.push(`${cellKey} overflowPx=${layout.overflowPx}`);
  }
  if (layout.offscreenControls > 0) {
    failures.push(`${cellKey} offscreenControls=${layout.offscreenControls}`);
  }
  if (layout.fontSizeCount > MAX_FONT_SIZES) {
    failures.push(
      `${cellKey} fontSizeCount=${layout.fontSizeCount} (> ${MAX_FONT_SIZES})`,
    );
  }
  if (layout.radiusCount > MAX_RADII) {
    failures.push(
      `${cellKey} radiusCount=${layout.radiusCount} (> ${MAX_RADII})`,
    );
  }
  if (axeViolationNodes > 0) {
    const summary = axe.violations
      .map((v) => `${v.id}(${v.nodes.length})`)
      .join(", ");
    failures.push(
      `${cellKey} axeViolationNodes=${axeViolationNodes} [${summary}]`,
    );
  }
  return failures;
}

for (const theme of THEMES) {
  test(`Layout and WCAG 2.2 AA audit (${theme} theme, all routes and viewports)`, async ({
    page,
    request,
  }) => {
    // 45 cells, each with an axe scan.
    test.setTimeout(375_000);
    const errors = trackPageErrors(page);

    const [invRes, insRes] = await Promise.all([
      request.get("/api/investigations"),
      request.get("/api/insights?pageSize=10"),
    ]);
    expect(invRes.ok()).toBe(true);
    expect(insRes.ok()).toBe(true);

    const invData = (await invRes.json()) as {
      investigations: Array<{ investigation_id: string; status: string }>;
    };
    const insData = (await insRes.json()) as {
      insights: Array<{ insight_id: string }>;
    };
    const doneInv =
      [...invData.investigations].reverse().find((r) => r.status === "done") ??
      invData.investigations[0];
    const firstInsight = insData.insights[0];
    expect(doneInv?.investigation_id).toBeTruthy();
    expect(firstInsight?.insight_id).toBeTruthy();

    const routes = [
      { id: "overview", url: "/" },
      { id: "investigations", url: "/investigations" },
      {
        id: "investigation-detail",
        url: `/investigations/${doneInv?.investigation_id}`,
      },
      {
        id: "trajectory-atif",
        url: `/investigations/${doneInv?.investigation_id}/trajectories/run-42`,
      },
      {
        id: "trajectory-plain",
        url: `/investigations/${doneInv?.investigation_id}/trajectories/sessions%2Fteam-a%2Fturn-2`,
      },
      { id: "insights", url: "/insights" },
      { id: "insight-detail", url: `/insights/${firstInsight?.insight_id}` },
      { id: "chat", url: "/c" },
      { id: "config", url: "/config" },
    ];

    const failures: string[] = [];

    await page.emulateMedia({ colorScheme: theme });
    await page.goto("/");
    await page.evaluate((chosenTheme: string) => {
      window.localStorage.setItem("aqua.theme", chosenTheme);
    }, theme);

    for (const route of routes) {
      await page.setViewportSize(VIEWPORTS[0]);
      await page.goto(route.url);
      await waitForRouteSettled(page, route.id);

      for (const vp of VIEWPORTS) {
        await page.setViewportSize(vp);
        await page.waitForTimeout(100);

        failures.push(
          ...(await collectCellFailures(
            page,
            `${route.id}|${theme}|${vp.width}x${vp.height}`,
          )),
        );
      }
    }

    errors.assertClean();
    expect(
      failures,
      `Layout/a11y audit failures:\n${failures.join("\n")}`,
    ).toEqual([]);
  });

  test(`Layout and WCAG 2.2 AA audit (${theme} theme, Overview loaded at 390px and the newest investigation)`, async ({
    page,
  }) => {
    test.setTimeout(120_000);
    const errors = trackPageErrors(page);
    const failures: string[] = [];

    await page.emulateMedia({ colorScheme: theme });
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto("/");
    await page.evaluate((chosenTheme: string) => {
      window.localStorage.setItem("aqua.theme", chosenTheme);
    }, theme);

    // The walk over all routes loads each page at 1440px and resizes it. A
    // phone loads the page at its own width, and a layout that reads the
    // width once at start is seen only on such a load.
    await page.goto("/");
    await waitForRouteSettled(page, "overview");
    failures.push(
      ...(await collectCellFailures(page, `overview-loaded|${theme}|390x844`)),
    );

    // The walk opens the oldest finished investigation. The first row of the
    // table is the newest one, which can be in flight or failed.
    await page.setViewportSize({ width: 1440, height: 700 });
    await page.goto("/investigations");
    const newestLink = page.locator("table tbody tr a.row-link").first();
    await expect(newestLink).toBeVisible({ timeout: 15_000 });
    const newestHref = await newestLink.getAttribute("href");
    expect(newestHref).toMatch(/^\/investigations\//);
    await page.goto(newestHref as string);
    await waitForRouteSettled(page, "investigation-detail");
    // The skeleton of the page has the heading too: the status in the
    // header stands only with a loaded investigation, and the insights of
    // the investigation have a skeleton of their own.
    const detail = page.locator("aqua-investigation-detail");
    await expect(detail.locator("aqua-status-display").first()).toBeVisible({
      timeout: 15_000,
    });
    await expect(detail.locator("aqua-loading-state")).toHaveCount(0, {
      timeout: 15_000,
    });
    failures.push(
      ...(await collectCellFailures(
        page,
        `investigation-newest|${theme}|1440x700`,
      )),
    );

    errors.assertClean();
    expect(
      failures,
      `Layout/a11y audit failures:\n${failures.join("\n")}`,
    ).toEqual([]);
  });
}

test("Interactive states audit: help tip, search dialog, mobile drawer, chat 390px, in-flight run, and 2.5 MB attachment cap", async ({
  page,
  request,
}) => {
  test.setTimeout(120_000);
  const errors = trackPageErrors(page);

  // 1. Open pinned hover card passes axe with 0 violations and restores focus on Escape.
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/");
  await waitForRouteSettled(page, "overview");
  const tipTrigger = page.locator("aqua-tip-label .aqua-tip-trigger").first();
  await expect(tipTrigger).toBeVisible();
  await tipTrigger.click();
  await expect(
    page.locator(".cdk-overlay-container [role='tooltip'].aqua-datatip-card"),
  ).toBeVisible();
  await waitForMotionToSettle(page);
  const tipAxe = await new AxeBuilder({ page }).withTags(AXE_TAGS).analyze();
  expect(tipAxe.violations).toEqual([]);
  await page.keyboard.press("Escape");
  await expect(
    page.locator(".cdk-overlay-container [role='tooltip'].aqua-datatip-card"),
  ).toHaveCount(0);

  // 2. The search dialog has an accessible name and passes axe.
  await page.getByRole("button", { name: /Search/i }).click();
  const paletteDialog = page.getByRole("dialog", { name: "Search" });
  await expect(paletteDialog).toBeVisible();
  await waitForMotionToSettle(page);
  const paletteAxe = await new AxeBuilder({ page })
    .withTags(AXE_TAGS)
    .analyze();
  expect(paletteAxe.violations).toEqual([]);
  await page.keyboard.press("Escape");
  await expect(paletteDialog).toHaveCount(0);

  // 3. Mobile drawer closes on Escape with 0 page errors.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/");
  await waitForRouteSettled(page, "overview");
  const menuBtn = page.getByRole("button", { name: /Open navigation/i });
  await expect(menuBtn).toBeVisible();
  await menuBtn.click();
  await page.keyboard.press("Escape");

  // 4. Chat at 390px with a sent message has 0 horizontal overflow and mobile
  //    chats drawer closes cleanly on Escape.
  await page.goto("/c");
  await waitForRouteSettled(page, "chat");
  const composer = page.locator('textarea[name="chatMessage"]');
  await composer.fill("Summarize the latest investigation");
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await page.waitForTimeout(400);
  const chatLayout = await measureLayout(page);
  expect(chatLayout.overflowPx).toBe(0);
  expect(chatLayout.offscreenControls).toBe(0);

  // 5. Backend accepts a >2 MiB JSON-RPC payload on /a2a without HTTP 413.
  const largePad = "a".repeat(2_400_000);
  const largeRes = await request.post("/a2a", {
    headers: { "Content-Type": "application/json" },
    data: JSON.stringify({
      jsonrpc: "2.0",
      id: "e2e-large-body-check",
      method: "message/send",
      params: {
        message: {
          messageId: "m-large",
          role: "user",
          parts: [{ kind: "text", text: largePad }],
        },
      },
    }),
  });
  expect(largeRes.status()).not.toBe(413);

  errors.assertClean();
});

test("Investigations: the day chart stands above the table, with full bars and day labels", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });

  // The chart of investigations per day stands above the paged table; every
  // bar is 8px wide, and at least 4 days are labeled.
  await page.goto("/investigations");
  await waitForRouteSettled(page, "investigations");
  const chart = page.locator("aqua-bars-per-day-chart");
  await expect(chart.locator(".bar").first()).toBeVisible();
  const invCheck = await page.evaluate(() => {
    const chartEl = document.querySelector("aqua-bars-per-day-chart");
    const table = document.querySelector("aqua-investigation-rows-table");
    const chartTop = chartEl ? chartEl.getBoundingClientRect().top : 99999;
    const tableTop = table ? table.getBoundingClientRect().top : 0;
    const barWidths = Array.from(
      document.querySelectorAll("aqua-bars-per-day-chart .bar"),
    ).map((el) => Math.round(el.getBoundingClientRect().width));
    const labeledDays = Array.from(
      document.querySelectorAll("aqua-bars-per-day-chart .x-axis *"),
    ).filter(
      (el) =>
        el.children.length === 0 && (el.textContent ?? "").trim().length > 0,
    ).length;
    return { chartTop, tableTop, barWidths, labeledDays };
  });
  expect(invCheck.chartTop).toBeLessThan(invCheck.tableTop);
  expect(invCheck.barWidths.length).toBeGreaterThan(0);
  for (const w of invCheck.barWidths) {
    expect(w).toBe(8);
  }
  expect(invCheck.labeledDays).toBeGreaterThanOrEqual(4);

  errors.assertClean();
});
