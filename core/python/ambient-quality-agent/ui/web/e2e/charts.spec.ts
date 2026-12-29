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
import { expect, type Locator, type Page, test } from "@playwright/test";
import { AXE_TAGS } from "./helpers/axe";
import { trackPageErrors } from "./helpers/mock-stack";
import { waitForMotionToSettle } from "./helpers/motion";

/**
 * The chart parts as a browser draws them, on the design gallery: the sizes
 * and shapes that only exist after layout, the keyboard path, and the widths.
 */

function sectionOf(page: Page, heading: string): Locator {
  return page
    .locator("aqua-section-sheet")
    .filter({ has: page.getByRole("heading", { name: heading, exact: true }) })
    .first();
}

async function readStyles(
  locator: Locator,
  properties: readonly string[],
): Promise<Record<string, string>> {
  return locator.evaluate((element, names) => {
    const style = getComputedStyle(element);
    return Object.fromEntries(
      names.map((name) => [name, style.getPropertyValue(name)]),
    );
  }, properties);
}

/** A token as the browser resolves it for a background color. */
async function resolveColor(page: Page, token: string): Promise<string> {
  return page.evaluate((name) => {
    const probe = document.createElement("span");
    probe.style.backgroundColor = `var(${name})`;
    document.body.append(probe);
    const color = getComputedStyle(probe).backgroundColor;
    probe.remove();
    return color;
  }, token);
}

async function openGallery(page: Page, width: number): Promise<void> {
  await page.setViewportSize({ width, height: 900 });
  await page.goto("/dev/gallery");
  await expect(
    page.getByRole("heading", { name: "Design kit gallery", level: 1 }),
  ).toBeVisible();
  await waitForMotionToSettle(page);
}

test.describe("Chart parts on the design gallery", () => {
  test("the line is 2px with round caps at the measured width, bars are 8px pills on a flat baseline, and tracks are 8px", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await openGallery(page, 1440);
    const first = await resolveColor(page, "--app-dataviz-3");
    const positive = await resolveColor(page, "--app-positive");
    const failed = await resolveColor(page, "--mat-sys-error");

    // Line chart: drawn at the pixel size of its plot, not scaled.
    const line = sectionOf(page, "Pass rate per day");
    const plot = line.getByRole("listbox");
    const plotBox = await plot.boundingBox();
    const layer = line.locator("svg.line-layer");
    await expect(layer).toHaveAttribute(
      "viewBox",
      `0 0 ${plotBox?.width} ${plotBox?.height}`,
    );
    expect(plotBox?.height).toBe(144);
    const path = layer.locator("path").first();
    expect(
      await readStyles(path, [
        "stroke-width",
        "stroke-linecap",
        "stroke-linejoin",
        "fill",
        "stroke",
      ]),
    ).toEqual({
      "stroke-width": "2px",
      "stroke-linecap": "round",
      "stroke-linejoin": "round",
      fill: "none",
      stroke: first,
    });
    // The sample month has one day without evaluated trajectories: two runs, one dot.
    await expect(layer.locator("path")).toHaveCount(2);
    await expect(layer.locator("circle")).toHaveCount(1);
    await expect(layer.locator("circle")).toHaveAttribute("r", "4");
    // Four ticks, four hairlines, no axis line.
    await expect(line.locator(".y-axis .tick")).toHaveText([
      "100%",
      "80%",
      "60%",
      "40%",
    ]);
    await expect(line.locator(".grid-line")).toHaveCount(4);
    expect(
      (await readStyles(line.locator(".grid-line").first(), ["height"]))[
        "height"
      ],
    ).toBe("1px");
    expect(
      await readStyles(line.locator(".y-axis .tick").first(), ["font-size"]),
    ).toEqual({ "font-size": "13px" });
    expect(
      await readStyles(line.locator(".aqua-chart-readout"), [
        "font-size",
        "background-color",
        "border-top-width",
      ]),
    ).toEqual({
      "font-size": "15px",
      "background-color": "rgba(0, 0, 0, 0)",
      "border-top-width": "0px",
    });

    // Bars: 8px wide, pill top, flat baseline, on the bottom grid line.
    const bars = sectionOf(page, "Investigations per day");
    const barsPlot = await bars.getByRole("listbox").boundingBox();
    expect(barsPlot?.height).toBe(112);
    const firstBar = bars
      .locator(".bar.aqua-chart-mark-positive:not(.under-part)")
      .first();
    const firstBarStyles = await readStyles(firstBar, [
      "width",
      "border-top-left-radius",
      "border-top-right-radius",
      "border-bottom-left-radius",
      "border-bottom-right-radius",
      "background-color",
    ]);
    expect(firstBarStyles["width"]).toBe("8px");
    expect(firstBarStyles["border-bottom-left-radius"]).toBe("0px");
    expect(firstBarStyles["border-bottom-right-radius"]).toBe("0px");
    expect(
      Number.parseFloat(firstBarStyles["border-top-left-radius"] ?? "0"),
    ).toBeGreaterThanOrEqual(4);
    // Done has the color of the status "Done".
    expect(firstBarStyles["background-color"]).toBe(positive);
    const firstBarBox = await firstBar.boundingBox();
    expect(
      Math.abs(
        (firstBarBox?.y ?? 0) +
          (firstBarBox?.height ?? 0) -
          ((barsPlot?.y ?? 0) + (barsPlot?.height ?? 0)),
      ),
    ).toBeLessThanOrEqual(0.5);

    // The failed part: the error color, a pill top, 2px above a part that is
    // flat on both ends.
    const failedPart = bars.locator(".bar.aqua-chart-mark-failed").first();
    const underPart = bars.locator(".bar.under-part").first();
    expect(
      (await readStyles(failedPart, ["background-color"]))["background-color"],
    ).toBe(failed);
    expect(
      (await readStyles(underPart, ["border-top-left-radius"]))[
        "border-top-left-radius"
      ],
    ).toBe("0px");
    const failedBox = await failedPart.boundingBox();
    const underBox = await underPart.boundingBox();
    expect(
      (underBox?.y ?? 0) - ((failedBox?.y ?? 0) + (failedBox?.height ?? 0)),
    ).toBeCloseTo(2, 1);
    // Two series: a legend with 8px round swatches under the plot.
    const swatch = bars.locator(".aqua-chart-swatch").first();
    expect(await readStyles(swatch, ["width", "height"])).toEqual({
      width: "8px",
      height: "8px",
    });
    // One series: no legend.
    await expect(
      sectionOf(page, "Impact per day").locator(".aqua-chart-legend"),
    ).toHaveCount(0);

    // The bar of a table row: one 8px track.
    const rowTrack = sectionOf(page, "Share failed")
      .locator("aqua-share-bar .aqua-chart-track")
      .first();
    expect((await readStyles(rowTrack, ["height"]))["height"]).toBe("8px");
    expect((await rowTrack.boundingBox())?.width).toBeGreaterThanOrEqual(120);

    // No floating tooltip over a day: the readout line carries the facts.
    await plot.hover({ position: { x: 20, y: 40 } });
    await expect(line.locator(".aqua-chart-readout")).toContainText("Nov 4");
    await expect(page.getByRole("tooltip")).toHaveCount(0);
    expect(await page.locator("aqua-chart-frame [title]").count()).toBe(0);

    errors.assertClean();
  });

  test("a chart is one keyboard stop with a readout that follows the arrow keys, and its table view passes axe", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await openGallery(page, 1440);
    const line = sectionOf(page, "Pass rate per day");
    const plot = line.getByRole("listbox", { name: "Pass rate per day" });
    const readout = line.locator(".aqua-chart-readout");
    const rest = await readout.innerText();
    expect(rest).toContain("Dec 2–4");

    await plot.focus();
    await expect(readout).toContainText("Dec 4 · 78%");
    const outline = await readStyles(plot, ["outline-width", "outline-style"]);
    expect(outline).toEqual({
      "outline-width": "3px",
      "outline-style": "solid",
    });
    await page.keyboard.press("ArrowLeft");
    await expect(readout).toContainText("Dec 3 · 82%");
    const activeId = await plot.getAttribute("aria-activedescendant");
    await expect(page.locator(`#${activeId}`)).toHaveAttribute(
      "aria-label",
      /^Dec 3: 82%/,
    );
    // The head row keeps its height, so the plot does not move.
    const before = await plot.boundingBox();
    await page.keyboard.press("Escape");
    await expect(readout).toHaveText(rest);
    expect((await plot.boundingBox())?.y).toBe(before?.y);

    // The stop in front of the plot is the toggle; the table has a header
    // row and one row for each day with a pass rate.
    await page.keyboard.press("Shift+Tab");
    await expect(
      line.getByRole("button", { name: "View as table: Pass rate per day" }),
    ).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(
      line.getByRole("table", { name: "Pass rate per day" }).getByRole("row"),
    ).toHaveCount(31);
    // The number columns of a chart table are right-aligned with tabular
    // numerals, as in every table; the first column is not.
    const rateTable = line.getByRole("table", { name: "Pass rate per day" });
    for (const cell of [
      rateTable.locator("thead th").nth(1),
      rateTable.locator("tbody tr").first().locator("td").nth(1),
      rateTable.locator("tbody tr").first().locator("td").last(),
    ]) {
      expect(
        await readStyles(cell, ["text-align", "font-variant-numeric"]),
      ).toEqual({
        "text-align": "right",
        "font-variant-numeric": "tabular-nums",
      });
    }
    expect(
      (
        await readStyles(
          rateTable.locator("tbody tr").first().locator("td").first(),
          ["text-align"],
        )
      )["text-align"],
    ).not.toBe("right");
    // The line chart names the day, the rate and the trajectories only.
    await expect(rateTable.locator("thead th")).toHaveText([
      "Day",
      "Pass rate",
      "Evaluated",
      "All trajectories",
    ]);
    const axe = await new AxeBuilder({ page })
      .include("aqua-rate-line-chart")
      .include("aqua-bars-per-day-chart")
      .include("aqua-share-bar")
      .withTags(AXE_TAGS)
      .analyze();
    expect(axe.violations).toEqual([]);

    errors.assertClean();
  });

  test("a selected day keeps its fill, also under the pointer and the keyboard", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await openGallery(page, 1440);
    const selectedFill = await resolveColor(
      page,
      "--mat-sys-primary-container",
    );
    const bars = sectionOf(page, "Investigations per day");
    const days = bars.getByRole("option");
    const readFill = (index: number) =>
      days
        .nth(index)
        .evaluate((element) => getComputedStyle(element).backgroundColor);

    // A click selects the day: the fill of a selected item, not the 8% layer
    // of the pointer that still rests on it.
    await days.nth(5).click();
    await expect(days.nth(5)).toHaveAttribute("aria-selected", "true");
    await expect.poll(() => readFill(5)).toBe(selectedFill);
    await page.mouse.move(0, 0);
    await expect.poll(() => readFill(5)).toBe(selectedFill);
    await expect(bars.locator(".col.selected")).toHaveCount(1);

    // The keyboard moves the active day; the selected day keeps its fill and
    // the active day has the state layer.
    await bars.getByRole("listbox").focus();
    await page.keyboard.press("ArrowLeft");
    await expect.poll(() => readFill(5)).toBe(selectedFill);
    await expect(bars.locator(".col.active")).toHaveCount(1);
    await expect(bars.locator(".col.active.selected")).toHaveCount(0);
    // Space selects the active day; the same day again clears the selection.
    await page.keyboard.press("Space");
    await expect(bars.locator(".col.selected.active")).toHaveCount(1);
    await expect
      .poll(() =>
        bars
          .locator(".col.selected")
          .evaluate((element) => getComputedStyle(element).backgroundColor),
      )
      .toBe(selectedFill);
    await page.keyboard.press("Space");
    await expect(bars.locator(".col.selected")).toHaveCount(0);

    errors.assertClean();
  });

  test("a dot on the top or the bottom grid line is drawn whole", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await openGallery(page, 1440);
    const weeks = sectionOf(page, "Pass rate per week");
    // The axis starts at 0% because a week is under 45%.
    await expect(weeks.locator(".y-axis .tick")).toHaveText([
      "100%",
      "67%",
      "33%",
      "0%",
    ]);
    const plotBox = await weeks.getByRole("listbox").boundingBox();
    const dots = weeks.locator("svg.line-layer circle");
    // The week alone at 0%, and the last week at 100%.
    await expect(dots).toHaveCount(2);
    const centers = await dots.evaluateAll((circles) =>
      circles.map((circle) => {
        const box = circle.getBoundingClientRect();
        return (box.top + box.bottom) / 2;
      }),
    );
    expect(centers[0]).toBeCloseTo(
      (plotBox?.y ?? 0) + (plotBox?.height ?? 0),
      0,
    );
    expect(centers[1]).toBeCloseTo(plotBox?.y ?? 0, 0);

    // No ancestor up to the sheet cuts into either dot.
    const cut = await dots.evaluateAll((circles) =>
      circles.flatMap((circle) => {
        const dot = circle.getBoundingClientRect();
        const clipped: string[] = [];
        for (
          let ancestor = circle.parentElement;
          ancestor && ancestor.tagName !== "MAT-CARD";
          ancestor = ancestor.parentElement
        ) {
          const style = getComputedStyle(ancestor);
          if (style.overflowX === "visible" && style.overflowY === "visible") {
            continue;
          }
          const box = ancestor.getBoundingClientRect();
          if (
            dot.top < box.top ||
            dot.bottom > box.bottom ||
            dot.left < box.left ||
            dot.right > box.right
          ) {
            clipped.push(ancestor.className.toString());
          }
        }
        return clipped;
      }),
    );
    expect(cut).toEqual([]);
    // The x labels of weeks come from their Mondays, not from their ranges.
    await expect(weeks.locator(".x-axis")).not.toContainText("–");

    errors.assertClean();
  });

  test("forced colors keep the marks apart, and reduced motion leaves only a color fade", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await page.emulateMedia({
      forcedColors: "active",
      reducedMotion: "reduce",
    });
    await openGallery(page, 1440);
    const system = await page.evaluate(() => {
      const probe = document.createElement("span");
      probe.style.forcedColorAdjust = "none";
      document.body.append(probe);
      const read = (color: string) => {
        probe.style.color = color;
        return getComputedStyle(probe).color;
      };
      const colors = {
        text: read("CanvasText"),
        highlight: read("Highlight"),
        canvas: read("Canvas"),
      };
      probe.remove();
      return colors;
    });

    const bars = sectionOf(page, "Investigations per day");
    expect(
      (
        await readStyles(
          bars.locator(".bar.aqua-chart-mark-positive").first(),
          ["background-color"],
        )
      )["background-color"],
    ).toBe(system.text);
    expect(
      (
        await readStyles(bars.locator(".bar.aqua-chart-mark-failed").first(), [
          "background-color",
        ])
      )["background-color"],
    ).toBe(system.highlight);
    expect(
      await readStyles(
        sectionOf(page, "Share failed").locator(".aqua-chart-track").first(),
        ["background-color", "border-top-width", "border-top-color"],
      ),
    ).toEqual({
      "background-color": system.canvas,
      "border-top-width": "1px",
      "border-top-color": system.text,
    });
    const line = sectionOf(page, "Pass rate per day");
    expect(
      (
        await readStyles(line.locator("svg.line-layer path").first(), [
          "stroke",
        ])
      )["stroke"],
    ).toBe(system.text);
    expect(
      (
        await readStyles(
          sectionOf(page, "Share failed")
            .locator("aqua-share-bar .part")
            .first(),
          ["background-color"],
        )
      )["background-color"],
    ).toBe(system.highlight);

    // The active day has an outline, not only a fill.
    const plot = line.getByRole("listbox");
    await plot.focus();
    const active = line.locator(".col.active");
    await expect(active).toHaveCount(1);
    expect(
      await readStyles(active, ["outline-style", "outline-width"]),
    ).toEqual({ "outline-style": "solid", "outline-width": "2px" });
    // Nothing moves: the only transition of a day is its background color.
    expect(
      await readStyles(line.locator(".col").first(), ["transition-property"]),
    ).toEqual({ "transition-property": "background-color" });

    errors.assertClean();
  });

  for (const width of [1024, 768]) {
    test(`at ${width}px the charts draw every day at the width of their plot`, async ({
      page,
    }) => {
      const errors = trackPageErrors(page);
      await openGallery(page, width);

      const line = sectionOf(page, "Pass rate per day");
      const lineBox = await line.getByRole("listbox").boundingBox();
      await expect(line.locator("svg.line-layer")).toHaveAttribute(
        "viewBox",
        `0 0 ${lineBox?.width} 144`,
      );
      await expect(line.getByRole("option")).toHaveCount(31);
      const share = sectionOf(page, "Impact per day");
      await expect(share.getByRole("option")).toHaveCount(31);
      await expect(share.locator(".aqua-chart-legend-row")).toHaveCount(0);
      await expect(
        sectionOf(page, "Investigations per day").locator(".bar-col"),
      ).toHaveCount(14);
      const overflow = await page.evaluate(
        () =>
          document.documentElement.scrollWidth -
          document.documentElement.clientWidth,
      );
      expect(overflow).toBeLessThanOrEqual(0);

      errors.assertClean();
    });
  }

  test("a tap on a day names that day in the readout", async ({
    browser,
    baseURL,
  }) => {
    const context = await browser.newContext({
      baseURL,
      hasTouch: true,
      viewport: { width: 390, height: 844 },
    });
    const page = await context.newPage();
    const errors = trackPageErrors(page);
    try {
      await page.goto("/dev/gallery");
      await expect(
        page.getByRole("heading", { name: "Design kit gallery", level: 1 }),
      ).toBeVisible();
      await waitForMotionToSettle(page);

      const bars = sectionOf(page, "Investigations per day");
      const day = bars.getByRole("option").nth(3);
      const label = (await day.getAttribute("aria-label")) ?? "";
      await day.scrollIntoViewIfNeeded();
      await day.tap();
      // "Nov 24: 3 done, 1 failed" reads "Nov 24 · 3 done, 1 failed".
      await expect(bars.locator(".aqua-chart-readout")).toHaveText(
        label.replace(": ", " · "),
      );
      errors.assertClean();
    } finally {
      await context.close();
    }
  });

  test("at 390px a bar chart draws the newest days that fit and nothing overflows", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await openGallery(page, 390);

    const share = sectionOf(page, "Impact per day");
    const options = share.getByRole("option");
    const count = await options.count();
    expect(count).toBeLessThan(31);
    await expect(share.locator(".aqua-chart-legend-row")).toHaveText(
      `Last ${count} days shown`,
    );
    // Each drawn day has 12px or more.
    const plotBox = await share.getByRole("listbox").boundingBox();
    expect((plotBox?.width ?? 0) / count).toBeGreaterThanOrEqual(12);
    await expect(options.last()).toHaveAttribute("aria-label", /^Dec 4/);

    // The line keeps every day at every width.
    const line = sectionOf(page, "Pass rate per day");
    await expect(line.getByRole("option")).toHaveCount(31);
    const lineBox = await line.getByRole("listbox").boundingBox();
    await expect(line.locator("svg.line-layer")).toHaveAttribute(
      "viewBox",
      `0 0 ${lineBox?.width} 144`,
    );

    // The readout keeps two lines, so the plot stays where it is when a day
    // becomes active and its facts wrap.
    const linePlot = line.getByRole("listbox");
    // Focus scrolls the page, so the position is taken in the document.
    const readTop = () =>
      linePlot.evaluate(
        (element) => element.getBoundingClientRect().top + window.scrollY,
      );
    const atRest = await readTop();
    await linePlot.focus();
    await expect(line.locator(".aqua-chart-readout")).toContainText(
      "Dec 4 · 78%",
    );
    expect(await readTop()).toBe(atRest);
    await page.keyboard.press("Escape");
    expect(await readTop()).toBe(atRest);

    // The bar column of a table leaves a narrow window.
    await expect(
      sectionOf(page, "Share failed").locator("aqua-share-bar").first(),
    ).toBeHidden();

    const overflow = await page.evaluate(
      () =>
        document.documentElement.scrollWidth -
        document.documentElement.clientWidth,
    );
    expect(overflow).toBeLessThanOrEqual(0);

    errors.assertClean();
  });
});
