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

// The ATIF step view against `make demo`, whose mock server answers the
// trajectory `run-42` with the design's sample run. Every request the page
// makes is recorded, to check that no third-party URL is loaded.

import { chromium } from "playwright";

const BASE_URL = process.env.AQUA_BASE_URL || "http://localhost:8080";
const TRAJECTORY_ID = "run-42";

/**
 * Lists the path of every insight. The Insights page shows ten per page,
 * ordered by impact, and the insight that lists the sample run can be on any
 * page.
 *
 * @param page Browser page; left on the last page of the list it read.
 * @returns Paths such as `/insights/<id>`, in the order the pages list them.
 */
async function listInsightPaths(page) {
  const paths = new Set();
  for (let pageNumber = 1; ; pageNumber++) {
    await page.goto(`${BASE_URL}/insights?page=${pageNumber}`, {
      waitUntil: "networkidle",
      timeout: 45000,
    });
    const hrefs = await page
      .locator('a[href*="/insights/"]')
      .evaluateAll((links) => links.map((link) => link.getAttribute("href")));
    const countBefore = paths.size;
    for (const href of hrefs) {
      paths.add(href.split("?")[0]);
    }
    // A page past the last one adds no insight.
    if (paths.size === countBefore) {
      return [...paths];
    }
  }
}

async function run() {
  console.log(`\n=== E2E: ATIF step view (${BASE_URL}) ===`);
  const browser = await chromium.launch();
  const page = await browser.newPage();
  const requested = [];
  page.on("request", (request) => requested.push(request.url()));

  try {
    console.log("1. Opening the sample run from the insight that lists it");
    const chip = page.locator(`a[href*="/trajectories/${TRAJECTORY_ID}"]`);
    let found = false;
    for (const path of await listInsightPaths(page)) {
      await page.goto(`${BASE_URL}${path}`, {
        waitUntil: "networkidle",
        timeout: 45000,
      });
      await page.waitForSelector('[data-tour="insight-actions"]', {
        timeout: 20000,
      });
      if ((await chip.count()) > 0) {
        await chip.first().click();
        found = true;
        break;
      }
    }
    if (!found) {
      throw new Error(`No insight lists the trajectory ${TRAJECTORY_ID}`);
    }
    await page.waitForSelector('[data-testid="atif-step-view"]', {
      timeout: 30000,
    });
    console.log("  ✓ The step view is the default view");

    console.log("2. The banner names the root's checks; the rest are listed");
    const banner = page.getByRole("region", {
      name: "Some review checks were not run on this trajectory",
    });
    await banner.waitFor({ timeout: 10000 });
    const bannerText = (await banner.textContent()) || "";
    if (!bannerText.includes("Unlisted-tool check")) {
      throw new Error("The banner does not name the unlisted-tool check");
    }
    if (!bannerText.includes("Not run for single items or subagents")) {
      throw new Error("The banner does not list the item checks");
    }
    console.log("  ✓ Banner found by its heading, with the check names");

    console.log("3. Badges, failures, context labels");
    const badges = await page.getByTestId("marker-badge").allTextContents();
    for (const expected of [
      "message[2]: could not be read (404)",
      "result: not recorded",
      "content[1]: outside the prefix",
      "trajectory: could not be read (404)",
      "steps[].message: dropped by the converter",
    ]) {
      if (!badges.some((text) => text.includes(expected))) {
        throw new Error(`No badge says "${expected}"`);
      }
    }
    if ((await page.getByTestId("failed-badge").count()) < 2) {
      throw new Error("Expected failed badges on a result and a step");
    }
    await page.getByTestId("context-boundary").waitFor();
    await page.getByText("Copied context").first().waitFor();
    console.log("  ✓ Badges, failed badges and context labels shown");

    console.log("4. The stored image loads through the attachment route");
    const image = page.locator('[data-testid="atif-step"] img').first();
    await image.scrollIntoViewIfNeeded();
    const src = (await image.getAttribute("src")) || "";
    if (
      !src.includes("/attachments/") ||
      (await image.getAttribute("loading")) !== "lazy"
    ) {
      throw new Error(`The image is not a lazy attachment-route image: ${src}`);
    }
    await page.waitForFunction(
      (el) => el.complete && el.naturalWidth > 0,
      await image.elementHandle(),
      { timeout: 15000 },
    );
    await image.click();
    await page.getByRole("dialog").waitFor({ timeout: 5000 });
    await page.keyboard.press("Escape");
    console.log("  ✓ Image shown and opened in the lightbox");

    console.log("5. The https image is a link and is never requested");
    const external = page.locator('a[href^="https://example.com/"]');
    if ((await external.count()) === 0) {
      throw new Error("The https image is not shown as a link");
    }
    const thirdParty = requested.filter((url) => url.includes("example.com"));
    if (thirdParty.length > 0) {
      throw new Error(`Third-party URLs were loaded: ${thirdParty.join(", ")}`);
    }
    console.log("  ✓ No third-party request");

    console.log("6. The raw JSON stays one click away");
    await page.getByRole("button", { name: "Raw JSON" }).click();
    await page.getByText('"schema_version": "ATIF-v1.8"').waitFor();
    console.log("  ✓ Raw JSON shown");

    console.log("\n✅ ATIF step view journey passed successfully.\n");
  } finally {
    await browser.close();
  }
}

run().catch((err) => {
  console.error("❌ ATIF step view test failed:", err);
  process.exit(1);
});
