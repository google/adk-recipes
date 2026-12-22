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

test.describe("Configuration and Chat CUJs", () => {
  test("Config renders the summary row, four groups of cards and the closed installation settings, and saves goal", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);

    await page.goto("/config");
    const main = page.getByRole("main");

    await expect(
      main.getByRole("heading", { name: "Configuration", level: 1 }),
    ).toBeVisible();

    for (const groupTitle of [
      "What AQuA reads",
      "What AQuA looks for",
      "When AQuA runs",
      "What AQuA knows",
    ]) {
      await expect(
        main.getByRole("heading", { name: groupTitle, level: 2, exact: true }),
      ).toBeVisible();
    }
    await expect(main.getByRole("heading", { level: 2 })).toHaveCount(4);
    // Two heading levels look like two: a group heading is larger than the
    // heading of a card under it, which has the size of the table text.
    const readType = (level: 2 | 3) =>
      main
        .getByRole("heading", { level })
        .first()
        .evaluate((heading) => {
          const style = getComputedStyle(heading);
          const probe = document.createElement("span");
          probe.style.fontSize = "var(--mat-sys-body-medium-size)";
          heading.append(probe);
          const bodyMedium = getComputedStyle(probe).fontSize;
          probe.remove();
          return {
            size: Number.parseFloat(style.fontSize),
            bodyMedium: Number.parseFloat(bodyMedium),
          };
        });
    const groupType = await readType(2);
    const cardType = await readType(3);
    expect(cardType.size).toBe(cardType.bodyMedium);
    expect(groupType.size).toBeGreaterThan(cardType.size);

    for (const cardTitle of [
      "Telemetry table",
      "Investigation selector",
      "Developer goal",
      "Investigation schedule",
      "Source snapshot",
      "Memory",
    ]) {
      await expect(
        main.getByRole("heading", { name: cardTitle, level: 3, exact: true }),
      ).toBeVisible();
    }

    // The summary row holds one link per group, and a link moves to its group.
    const summary = main.getByRole("navigation", {
      name: "Configuration summary",
    });
    await expect(summary.getByRole("link")).toHaveCount(4);
    await expect(summary.locator("aqua-loading-state")).toHaveCount(0);
    await summary.getByRole("link", { name: /^Knows/ }).click();
    await expect(page).toHaveURL(/\/config(\?[^#]*)?#knows$/);
    await expect(
      main.getByRole("heading", { name: "What AQuA knows", level: 2 }),
    ).toBeInViewport();

    // Goal card loads non-empty text and persists edits across reload.
    const goalBox = main.getByRole("textbox", { name: "Developer goal" });
    await expect(goalBox).toBeVisible();
    const initialGoal = await goalBox.inputValue();
    expect(initialGoal.length).toBeGreaterThan(0);

    const marker = `E2E parity check ${Date.now()}`;
    await goalBox.fill(`${initialGoal}\n\n${marker}`);

    const saveGoalRes = page.waitForResponse(
      (res) =>
        res.request().method() === "PUT" &&
        res.url().includes("/api/goal") &&
        res.ok(),
    );
    const refetchGoalRes = page.waitForResponse(
      (res) =>
        res.request().method() === "GET" &&
        res.url().endsWith("/api/goal") &&
        res.ok(),
    );
    await main.getByRole("button", { name: "Save goal" }).click();
    await saveGoalRes;
    await refetchGoalRes;
    await expect(main.getByText("Saved", { exact: true })).toBeVisible();

    await page.reload();
    await expect(
      page.getByRole("main").getByRole("textbox", { name: "Developer goal" }),
    ).toHaveValue(new RegExp(marker));

    // Restore initial goal cleanly.
    await page
      .getByRole("main")
      .getByRole("textbox", { name: "Developer goal" })
      .fill(initialGoal);
    const restoreRes = page.waitForResponse(
      (res) =>
        res.request().method() === "PUT" &&
        res.url().includes("/api/goal") &&
        res.ok(),
    );
    const restoreRefetchRes = page.waitForResponse(
      (res) =>
        res.request().method() === "GET" &&
        res.url().endsWith("/api/goal") &&
        res.ok(),
    );
    await page
      .getByRole("main")
      .getByRole("button", { name: "Save goal" })
      .click();
    await restoreRes;
    await restoreRefetchRes;

    // Telemetry table Check succeeds cleanly in demo mode.
    const telemetryCard = main.locator("aqua-config-telemetry-card");
    const telemetryCheckRes = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res.url().includes("/api/telemetry/check") &&
        res.status() === 200,
    );
    await telemetryCard
      .getByRole("button", { name: "Check table", exact: true })
      .click();
    await telemetryCheckRes;
    await expect(
      telemetryCard.getByText("AQuA can read this table"),
    ).toBeVisible();

    // Memory card lists stored memories; the installation settings open on demand.
    await expect(
      page
        .getByRole("main")
        .getByRole("button", { name: /Delete memory/i })
        .first(),
    ).toBeVisible();
    await expect(
      page.getByRole("main").getByText("travel_desk_agent").first(),
    ).toBeVisible();
    const settings = main.locator("aqua-config-effective-card");
    const settingsHeader = settings.getByRole("button", {
      name: /^Installation settings/,
    });
    await expect(settingsHeader).toHaveAttribute("aria-expanded", "false");
    await expect(settings.getByText("Raw configuration")).toBeHidden();
    await settingsHeader.click();
    await expect(settingsHeader).toHaveAttribute("aria-expanded", "true");
    const rawHeader = settings.getByRole("button", {
      name: "Raw configuration",
    });
    await expect(rawHeader).toBeVisible();
    await rawHeader.click();
    await expect(
      settings.getByRole("region", { name: "Raw configuration JSON" }),
    ).toBeVisible();

    errors.assertClean();
  });

  test("The rail lists the chats and sending a prompt streams an A2A response cleanly", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);

    await page.goto("/c");

    // Primary navigation rail links directly to the four top-level destinations
    // and holds New chat and the chat history list in the same sidebar.
    const nav = page.getByRole("navigation", { name: "Primary navigation" });
    await expect(nav).toBeVisible();
    await expect(nav.getByRole("link", { name: "Overview" })).toBeVisible();
    await expect(
      nav.getByRole("link", { name: "Investigations" }),
    ).toBeVisible();
    await expect(nav.getByRole("link", { name: "Insights" })).toBeVisible();
    await expect(
      nav.getByRole("link", { name: "Configuration" }),
    ).toBeVisible();
    await expect(nav.getByRole("button", { name: "New chat" })).toBeVisible();

    // Composer connects and streams an A2A reply to a user prompt.
    const composer = page.getByPlaceholder("Ask anything");
    await expect(composer).toBeVisible();
    await expect(composer).toBeEnabled({ timeout: 15_000 });

    const prompt = "What are the top insights right now?";
    await composer.fill(prompt);

    const a2aResponse = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res.url().includes("/a2a") &&
        res.status() === 200,
    );
    await page.getByRole("button", { name: "Send", exact: true }).click();
    await a2aResponse;

    // Streamed canned prose for "insights" arrives and the chat is recorded in URL + transcript.
    await expect(
      page.getByText(/insights with the most trajectories behind them/i),
    ).toBeVisible({ timeout: 15_000 });
    await expect(page).toHaveURL(/\/c\?.*id=/);
    await expect(
      page.getByRole("main").getByText(prompt).first(),
    ).toBeVisible();

    // Sending a question from Home's AskBar hands off to /c and streams cleanly.
    await page.goto("/");
    const homeQuestion = "Summarize the latest run";
    await page.getByLabel("Ask AQuA").fill(homeQuestion);
    await page.getByRole("button", { name: "Send", exact: true }).click();
    await expect(page).toHaveURL(/\/c\?/);
    await expect(page.getByText(/The newest investigation is/i)).toBeVisible({
      timeout: 15_000,
    });

    errors.assertClean();
  });

  test("Chat sends a file attachment inside the A2A request payload", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);

    await page.goto("/c");
    const composer = page.locator('textarea[name="chatMessage"]');
    await expect(composer).toBeVisible();
    await expect(composer).toBeEnabled({ timeout: 15_000 });

    const fileInput = page.locator('input[type="file"]');
    await fileInput.setInputFiles({
      name: "trace-notes.txt",
      mimeType: "text/plain",
      buffer: Buffer.from("failure trace attachment payload", "utf-8"),
    });
    await expect(page.getByText("trace-notes.txt")).toBeVisible();
    await composer.fill("Inspect this attached note");

    const a2aRequestPromise = page.waitForRequest(
      (req) => req.method() === "POST" && req.url().includes("/a2a"),
      { timeout: 10_000 },
    );
    const a2aResponsePromise = page.waitForResponse(
      (res) =>
        res.request().method() === "POST" &&
        res.url().includes("/a2a") &&
        res.status() === 200,
      { timeout: 10_000 },
    );
    await page.getByRole("button", { name: "Send", exact: true }).click();

    const a2aRequest = await a2aRequestPromise;
    await a2aResponsePromise;

    const payload = a2aRequest.postDataJSON() as {
      params?: {
        message?: {
          parts?: Array<{
            kind?: string;
            file?: { name?: string; bytes?: string; mimeType?: string };
            raw?: string;
          }>;
        };
      };
    };
    const parts = payload?.params?.message?.parts ?? [];
    const hasFilePart = parts.some(
      (part) =>
        part.kind === "file" ||
        typeof part.file?.bytes === "string" ||
        typeof part.raw === "string",
    );
    expect(hasFilePart).toBe(true);

    errors.assertClean();
  });
});
