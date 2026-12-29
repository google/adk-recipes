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
import {
  type RunningMockStack,
  startMockStack,
  trackPageErrors,
} from "./helpers/mock-stack";
import { type DailyApiResponse, resolvePassRateNow } from "./helpers/pass-rate";

test.describe("Degenerate datasets and read-only viewer mode", () => {
  test.describe("MOCK_FAILURE_RATE=0 (healthy agent with zero failures or insights)", () => {
    let stack: RunningMockStack;

    test.beforeAll(async () => {
      stack = await startMockStack({
        dataset: "failure-zero",
      });
    });

    test.afterAll(async () => {
      if (stack) await stack.stop();
    });

    test("Home and Insights render sensible empty states with zero console/page/5xx errors", async ({
      page,
    }) => {
      const errors = trackPageErrors(page);

      const dailyResponse = page.waitForResponse(
        (res) =>
          res.url().includes("/api/daily") &&
          res.url().includes("trigger=ambient") &&
          res.ok(),
      );
      await page.goto(`${stack.baseUrl}/`);
      const daily = (await (await dailyResponse).json()) as DailyApiResponse;
      const main = page.getByRole("main");

      const summary = main.getByRole("region", {
        name: "Monitoring summary",
      });
      await expect(summary).toBeVisible();
      // No trajectory of this data set fails, so the days the API
      // returned give a pass rate of 100%, and the tile prints it.
      expect(resolvePassRateNow(daily.days)).toBe(1);
      await expect(
        summary.locator(".tile").filter({ hasText: "Pass rate" }),
      ).toContainText("100%");
      await expect(
        summary.locator(".tile").filter({ hasText: "Open insights" }),
      ).toContainText("0");

      // No insight is open, and the page says how much was looked at: a
      // sentence, not a table without rows.
      const sentence = main.getByText(/^No open insights in /);
      await expect(sentence).toBeVisible();
      await expect(
        main.getByRole("table", { name: "What is failing now" }),
      ).toHaveCount(0);
      // A block without content: one muted body-medium sentence at the
      // start of its sheet, not a centered bold heading.
      const style = await sentence.evaluate((el) => {
        const own = getComputedStyle(el);
        const sheet = el.closest("mat-card") as HTMLElement;
        const probe = document.createElement("span");
        probe.style.color = "var(--mat-sys-on-surface-variant)";
        probe.style.fontSize = "var(--mat-sys-body-medium-size)";
        el.append(probe);
        const muted = getComputedStyle(probe);
        const result = {
          sameColor: own.color === muted.color,
          sameSize: own.fontSize === muted.fontSize,
          weight: own.fontWeight,
          startGap: Math.round(
            el.getBoundingClientRect().left -
              sheet.getBoundingClientRect().left -
              Number.parseFloat(getComputedStyle(sheet).paddingLeft),
          ),
        };
        probe.remove();
        return result;
      });
      expect(style).toEqual({
        sameColor: true,
        sameSize: true,
        weight: "400",
        startGap: 0,
      });
      await expect(main.locator("aqua-empty-state")).toHaveCount(0);
      await expect(main).not.toContainText("NaN");

      await page.goto(`${stack.baseUrl}/insights`);
      await expect(main.getByText(/^No open insights in /)).toBeVisible();
      await expect(main).not.toContainText("NaN");

      errors.assertClean();
    });

    test("Investigations renders a sensible empty state with zero console/page/5xx errors", async ({
      page,
    }) => {
      const errors = trackPageErrors(page);

      await page.goto(`${stack.baseUrl}/investigations`);
      const main = page.getByRole("main");
      await expect(main.getByRole("table")).toBeVisible();
      await main
        .getByRole("listbox", { name: "Additional filters" })
        .getByRole("option", { name: "Failed or stalled" })
        .click();
      await expect(page).toHaveURL(/[?&]attention=1/);
      await expect(main).not.toContainText("NaN");

      errors.assertClean();
    });
  });

  test.describe("MOCK_DROP_RATE=1 (nothing survives ingestion)", () => {
    let stack: RunningMockStack;

    test.beforeAll(async () => {
      stack = await startMockStack({
        dataset: "drop-all",
      });
    });

    test.afterAll(async () => {
      if (stack) await stack.stop();
    });

    test("Home and Insights degrade cleanly without NaN or errors", async ({
      page,
    }) => {
      const errors = trackPageErrors(page);

      await page.goto(`${stack.baseUrl}/`);
      const main = page.getByRole("main");

      const summary = main.getByRole("region", {
        name: "Monitoring summary",
      });
      await expect(summary).toBeVisible();
      // No trajectory got a verdict: the pass rate tile has no number.
      const passRateTile = summary
        .locator(".tile")
        .filter({ hasText: "Pass rate" });
      await expect(passRateTile.locator(".value")).toHaveText("—");
      await expect(
        main.getByText(
          /^No automatic investigation evaluated a trajectory in the last /,
        ),
      ).toBeVisible();
      await expect(
        main.getByText("No investigation has evaluated a trajectory yet."),
      ).toBeVisible();
      await expect(
        main.getByRole("table", { name: "What is failing now" }),
      ).toHaveCount(0);
      await expect(main).not.toContainText("NaN");
      await expect(main.locator("aqua-error-state")).toHaveCount(0);

      await page.goto(`${stack.baseUrl}/insights`);
      await expect(
        main.getByText("No investigation has evaluated a trajectory yet."),
      ).toBeVisible();
      await expect(main).not.toContainText("NaN");

      errors.assertClean();
    });

    test("Investigations degrades cleanly without NaN or errors", async ({
      page,
    }) => {
      const errors = trackPageErrors(page);

      await page.goto(`${stack.baseUrl}/investigations`);
      const main = page.getByRole("main");
      await expect(main.getByRole("table")).toBeVisible();
      await expect(main).not.toContainText("NaN");

      errors.assertClean();
    });
  });

  test.describe("Read-only viewer mode (build_read_only_dashboard_app)", () => {
    let stack: RunningMockStack;

    test.beforeAll(async () => {
      stack = await startMockStack({
        dataset: "default",
        mode: "viewer",
      });
    });

    test.afterAll(async () => {
      if (stack) await stack.stop();
    });

    test("refuses POST/PUT mutations with 405, marks shell with aqua-viewer meta, and hides Chat/Config/write controls", async ({
      page,
      request,
    }) => {
      const errors = trackPageErrors(page);

      // Server-side read-only contract: 405 on writes, 501 on chat routes,
      // no-store + <meta name="aqua-viewer" content="1"> on shell.
      const postInv = await request.post(
        `${stack.baseUrl}/api/investigations`,
        {
          data: {},
        },
      );
      expect(postInv.status()).toBe(405);
      expect(postInv.headers()["allow"]).toBe("GET, HEAD");

      const postDismiss = await request.post(
        `${stack.baseUrl}/api/insights/nonexistent/dismiss`,
        { data: {} },
      );
      expect(postDismiss.status()).toBe(405);

      const putGoal = await request.put(`${stack.baseUrl}/api/goal`, {
        data: { goal: "blocked" },
      });
      expect(putGoal.status()).toBe(405);

      const a2aCard = await request.get(
        `${stack.baseUrl}/a2a/aqa_chat/.well-known/agent-card.json`,
      );
      expect(a2aCard.status()).toBe(501);

      const shellRes = await request.get(`${stack.baseUrl}/`);
      expect(shellRes.status()).toBe(200);
      expect(shellRes.headers()["cache-control"]).toBe("no-store");
      expect(await shellRes.text()).toContain(
        '<meta name="aqua-viewer" content="1">',
      );

      // Client-side viewer mode renders read-only views and hides chat, config,
      // and all write controls.
      await page.goto(`${stack.baseUrl}/`);
      const hasViewerMeta = await page.evaluate(
        () =>
          document.querySelector('meta[name="aqua-viewer"][content="1"]') !==
          null,
      );
      expect(hasViewerMeta).toBe(true);

      const main = page.getByRole("main");
      await expect(
        main.getByRole("heading", { name: "Overview", level: 1 }),
      ).toBeVisible();
      await expect(
        main.getByRole("region", { name: "Monitoring summary" }),
      ).toBeVisible();
      await expect(
        main.getByRole("table", { name: "What is failing now" }),
      ).toBeVisible();

      // Primary navigation rail hides chat, config, and write controls.
      await expect(
        page.getByRole("navigation", { name: "Primary navigation" }),
      ).toBeVisible();
      await expect(
        page.getByRole("link", { name: "Configuration" }),
      ).toHaveCount(0);
      await expect(page.getByLabel("Ask AQuA")).toHaveCount(0);
      await expect(page.getByRole("button", { name: /New chat/i })).toHaveCount(
        0,
      );
      await expect(
        page.getByRole("button", { name: "Run investigation" }),
      ).toHaveCount(0);
      await expect(
        main.getByRole("button", { name: /Diagnose in chat:/i }),
      ).toHaveCount(0);
      await expect(
        main.getByRole("button", { name: /Dismiss insight:/i }),
      ).toHaveCount(0);
      await expect(
        main.getByRole("button", { name: /More actions:/i }),
      ).toHaveCount(0);

      // Navigating directly to /config or /c redirects back to /.
      await page.goto(`${stack.baseUrl}/config`);
      await expect(page).toHaveURL(`${stack.baseUrl}/`);
      await page.goto(`${stack.baseUrl}/c`);
      await expect(page).toHaveURL(`${stack.baseUrl}/`);

      // Insights list & detail hide Merge, Dismiss, Copy, and Diagnose controls.
      await page.goto(`${stack.baseUrl}/insights`);
      const firstInsight = main.getByRole("link").first();
      await expect(firstInsight).toBeVisible();
      await expect(
        page.getByRole("button", { name: /Merge duplicates/i }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: /Dismiss insight/i }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: /Diagnose in chat/i }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: /More actions:/i }),
      ).toHaveCount(0);

      await firstInsight.click();
      await expect(main.getByRole("heading", { level: 1 })).toBeVisible();
      await expect(
        page.getByRole("button", { name: /Copy as bug report/i }),
      ).toHaveCount(0);
      await expect(
        page.getByRole("button", { name: /Diagnose in chat/i }),
      ).toHaveCount(0);

      errors.assertClean();
    });
  });
});
