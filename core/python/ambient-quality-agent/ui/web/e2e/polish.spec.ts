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

import { expect, type Page, test } from "@playwright/test";
import { trackPageErrors } from "./helpers/mock-stack";
import { waitForMotionToSettle } from "./helpers/motion";

/**
 * Detail checks that a first-paint audit at thumbnail scale cannot see:
 * content that is off-center inside its control, cards nested in cards, focus
 * rings that are doubled, and controls that move when their state changes.
 */

const CENTER_TOLERANCE_PX = 1;

/** Reports controls whose icon or one-line label is off-center, and nested cards. */
async function collectGeometryDefects(page: Page): Promise<string[]> {
  return page.evaluate((tolerance) => {
    const defects: string[] = [];
    const isVisible = (el: Element): boolean => {
      const rect = el.getBoundingClientRect();
      const style = getComputedStyle(el);
      return (
        rect.width > 0 &&
        rect.height > 0 &&
        style.visibility !== "hidden" &&
        style.display !== "none"
      );
    };
    const nameOf = (el: Element): string =>
      (el.getAttribute("aria-label") || el.textContent || "")
        .trim()
        .replace(/\s+/g, " ")
        .slice(0, 40);

    const controls = document.querySelectorAll(
      "button.mdc-button, a.mdc-button, button.mat-mdc-icon-button",
    );
    for (const el of controls) {
      if (!isVisible(el)) continue;
      const box = el.getBoundingClientRect();
      const centerX = (box.left + box.right) / 2;
      const centerY = (box.top + box.bottom) / 2;

      let top = Number.POSITIVE_INFINITY;
      let bottom = Number.NEGATIVE_INFINITY;
      let lines = 0;
      const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
      while (walker.nextNode()) {
        const node = walker.currentNode;
        const parent = node.parentElement;
        if (!(node.textContent ?? "").trim() || !parent) continue;
        if (!isVisible(parent) || parent.closest(".aqua-sr-only")) continue;
        const range = document.createRange();
        range.selectNodeContents(node);
        for (const rect of range.getClientRects()) {
          if (rect.width === 0) continue;
          top = Math.min(top, rect.top);
          bottom = Math.max(bottom, rect.bottom);
          lines += 1;
        }
      }
      if (lines === 1) {
        const offset = (top + bottom) / 2 - centerY;
        if (Math.abs(offset) > tolerance) {
          defects.push(
            `label ${offset.toFixed(1)}px off-center: "${nameOf(el)}"`,
          );
        }
      }

      for (const icon of el.querySelectorAll("mat-icon")) {
        if (!isVisible(icon)) continue;
        const glyph = (
          icon.querySelector("svg") ?? icon
        ).getBoundingClientRect();
        const offsetY = (glyph.top + glyph.bottom) / 2 - centerY;
        if (lines <= 1 && Math.abs(offsetY) > tolerance) {
          defects.push(
            `icon ${offsetY.toFixed(1)}px off-center (y): "${nameOf(el)}"`,
          );
        }
        if (el.matches(".mat-mdc-icon-button")) {
          const offsetX = (glyph.left + glyph.right) / 2 - centerX;
          if (Math.abs(offsetX) > tolerance) {
            defects.push(
              `icon ${offsetX.toFixed(1)}px off-center (x): "${nameOf(el)}"`,
            );
          }
        }
      }
    }

    for (const card of document.querySelectorAll("mat-card mat-card")) {
      if (isVisible(card))
        defects.push(`card nested in a card: ${card.className}`);
    }
    return [...new Set(defects)];
  }, CENTER_TOLERANCE_PX);
}

test("Controls keep icons and labels centered and cards are not nested, on every route", async ({
  page,
  request,
}) => {
  test.setTimeout(120_000);
  const errors = trackPageErrors(page);

  const [invRes, insRes] = await Promise.all([
    request.get("/api/investigations"),
    request.get("/api/insights?pageSize=10"),
  ]);
  const invData = (await invRes.json()) as {
    investigations: Array<{ investigation_id: string; status: string }>;
  };
  const insData = (await insRes.json()) as {
    insights: Array<{ insight_id: string }>;
  };
  const doneId =
    invData.investigations.find((inv) => inv.status === "done")
      ?.investigation_id ?? invData.investigations[0]?.investigation_id;
  const insightId = insData.insights[0]?.insight_id;
  expect(doneId).toBeTruthy();
  expect(insightId).toBeTruthy();

  const routes = [
    "/",
    "/investigations",
    `/investigations/${doneId}`,
    `/investigations/${doneId}/trajectories/run-42`,
    "/insights",
    `/insights/${insightId}`,
    "/c",
    "/config",
  ];

  await page.setViewportSize({ width: 1440, height: 900 });
  const failures: string[] = [];
  for (const route of routes) {
    await page.goto(route);
    await expect(page.getByRole("main")).toBeVisible();
    await page.waitForLoadState("networkidle");
    for (const defect of await collectGeometryDefects(page)) {
      failures.push(`${route}: ${defect}`);
    }
  }

  errors.assertClean();
  expect(failures, failures.join("\n")).toEqual([]);
});

test("Segmented toggle: equal segments, a pill that slides under the selected one, labels that stay put, and one 3px Material focus indicator", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/");

  const group = page.getByRole("radiogroup", { name: "Period" });
  await expect(group).toBeVisible();

  /** Segment boxes, label positions and the pill, relative to the group. */
  const measure = () =>
    group.evaluate((el) => {
      const origin = el.getBoundingClientRect().left;
      const round = (n: number) => Math.round(n * 10) / 10;
      const segments = Array.from(el.querySelectorAll("mat-button-toggle"));
      const pill = getComputedStyle(el, "::before");
      return {
        widths: segments.map((s) => round(s.getBoundingClientRect().width)),
        labels: segments.map((s) => {
          const range = document.createRange();
          range.selectNodeContents(
            s.querySelector(".mat-button-toggle-label-content") as Element,
          );
          return round(range.getBoundingClientRect().left - origin);
        }),
        pillWidth: round(Number.parseFloat(pill.width)),
        pillTranslate: pill.translate,
        pillSlide: `${pill.transitionProperty} ${pill.transitionDuration}`,
        checkMarks: Array.from(
          el.querySelectorAll("mat-pseudo-checkbox"),
        ).filter((c) => (c as HTMLElement).offsetParent !== null).length,
        inks: segments.map((s) => getComputedStyle(s).color),
      };
    });

  const before = await measure();
  expect(new Set(before.widths).size).toBe(1);
  expect(before.pillWidth).toBe(before.widths[0]);
  // The second segment is checked at the start: the pill is under it.
  expect(before.pillTranslate).toBe("100%");
  expect(before.pillSlide).toBe("translate 0.4s");
  expect(before.checkMarks).toBe(0);

  await group.getByRole("radio", { name: "14 days", exact: true }).click();
  await expect(
    group.getByRole("radio", { name: "14 days", exact: true }),
  ).toHaveAttribute("aria-checked", "true");

  // The pill moves one segment back; no segment and no label moves.
  await expect.poll(async () => (await measure()).pillTranslate).toBe("0%");
  const after = await measure();
  expect(after.widths).toEqual(before.widths);
  expect(after.labels).toEqual(before.labels);
  expect(after.checkMarks).toBe(0);

  // The third segment reaches the 90 days a URL could already ask for.
  await group.getByRole("radio", { name: "90 days", exact: true }).click();
  await expect(
    group.getByRole("radio", { name: "90 days", exact: true }),
  ).toHaveAttribute("aria-checked", "true");
  await expect(page).toHaveURL(/[?&]days=90(&|$)/);
  await group.getByRole("radio", { name: "14 days", exact: true }).click();
  await expect.poll(async () => (await measure()).pillTranslate).toBe("0%");

  // The label carries the state too: the selected one has the primary ink
  // and the other a dimmer one. The pointer rests on the selected segment,
  // so the other segment is not hovered.
  await waitForMotionToSettle(page);
  const inks = (await measure()).inks;
  expect(inks[0]).not.toBe(inks[1]);

  // Keyboard focus draws only Material's 3px strong focus indicator, with no
  // second native outline.
  await group.getByRole("radio", { name: "14 days", exact: true }).focus();
  await page.keyboard.press("ArrowRight");
  const ring = await page.evaluate(() => {
    const active = document.activeElement;
    if (!active) return null;
    const own = getComputedStyle(active);
    const indicator = getComputedStyle(active, "::before");
    return {
      outlineStyle: own.outlineStyle,
      indicatorWidth: indicator.borderTopWidth,
    };
  });
  expect(ring?.outlineStyle).toBe("none");
  expect(ring?.indicatorWidth).toBe("3px");

  errors.assertClean();
});

test("A filter stays where it is when it makes the page shorter, on Investigations", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });

  await page.goto("/investigations");
  const group = page
    .getByRole("main")
    .getByRole("listbox", { name: "Additional filters" });
  await expect(group).toBeVisible();
  const attention = group.getByRole("option", { name: "Failed or stalled" });
  const rows = page.locator("main aqua-investigation-rows-table tbody tr");
  await expect(rows.first()).toBeVisible();

  // Put the filter in the middle of the window, as a reader who scrolled
  // down to the table has it. The page's entrance moves it until it ends.
  await waitForMotionToSettle(page);
  await group.evaluate((el) => el.scrollIntoView({ block: "center" }));
  const place = () =>
    group.evaluate((el) => ({
      top: Math.round(el.getBoundingClientRect().top),
      scrollY: Math.round(window.scrollY),
    }));
  const before = await place();
  const rowsBefore = await rows.count();
  expect(before.scrollY).toBeGreaterThan(0);

  // The rows arrive from the server after the click. The page is measured
  // once the browser has drawn them: a measurement between the change and
  // the frame would itself move the scroll position.
  const drawn = () =>
    page.evaluate(
      () =>
        new Promise<void>((resolve) =>
          requestAnimationFrame(() => requestAnimationFrame(() => resolve())),
        ),
    );

  // The table shows its loading state between two lists: it has no rows
  // then, and the page is measured when the rows of the new list are drawn.
  const countListedRows = async () => {
    const count = await rows.count();
    return count > 0 ? count : Number.NaN;
  };

  // The click of a reader: at the place of the chip, with nothing that
  // scrolls. Playwright's own click scrolls the element to an edge of the
  // window when it retries on an element that moved between two frames, as
  // the chip does while the browser and the page settle the position; that
  // scroll would be measured here as a move of the page.
  const clickInPlace = async () => {
    const box = await attention.boundingBox();
    if (!box) throw new Error("The filter chip is not drawn");
    await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
  };

  // Few investigations need attention, so the table gets much shorter.
  await clickInPlace();
  await expect(page).toHaveURL(/[?&]attention=1/);
  await expect.poll(countListedRows).toBeLessThan(rowsBefore);
  await drawn();
  expect(await place()).toEqual(before);
  const rowsUnderFilter = await rows.count();

  // Back to all of them: still in place. The list is read again, and the
  // demo can have started an investigation since, so the table is only
  // known to be longer than under the filter.
  await clickInPlace();
  await expect(page).not.toHaveURL(/[?&]attention=1/);
  await expect.poll(countListedRows).toBeGreaterThan(rowsUnderFilter);
  await drawn();
  expect(await place()).toEqual(before);

  errors.assertClean();
});

/**
 * Measures how far the focus ring of the focused control is cut.
 *
 * The ring is Material's indicator (a bordered pseudo-element) or an outline
 * on the control or on one of its two nearest ancestors.
 *
 * @param page The Playwright page with a focused control.
 * @returns The largest cut in px by an ancestor that clips or by the window,
 *     or -1 when the control shows no ring.
 */
async function focusRingCut(page: Page): Promise<number> {
  return page.evaluate(() => {
    const px = (value: string) => Number.parseFloat(value) || 0;
    const active = document.activeElement as HTMLElement;
    const candidates: Element[] = [
      active,
      ...active.querySelectorAll(".mat-focus-indicator"),
    ];
    for (let el = active.parentElement, i = 0; el && i < 2; i++) {
      candidates.push(el);
      el = el.parentElement;
    }
    let owner: Element | null = null;
    let ring = { left: 0, top: 0, right: 0, bottom: 0 };
    for (const el of candidates) {
      const box = el.getBoundingClientRect();
      const before = getComputedStyle(el, "::before");
      if (
        before.content !== "none" &&
        before.display !== "none" &&
        before.position === "absolute" &&
        before.borderTopStyle !== "none" &&
        px(before.borderTopWidth) >= 2
      ) {
        const own = getComputedStyle(el);
        ring = {
          left: box.left + px(own.borderLeftWidth) + px(before.marginLeft),
          top: box.top + px(own.borderTopWidth) + px(before.marginTop),
          right: box.right - px(own.borderRightWidth) - px(before.marginRight),
          bottom:
            box.bottom - px(own.borderBottomWidth) - px(before.marginBottom),
        };
        owner = el;
        break;
      }
      const style = getComputedStyle(el);
      if (style.outlineStyle !== "none" && px(style.outlineWidth) >= 2) {
        const reach = px(style.outlineOffset) + px(style.outlineWidth);
        ring = {
          left: box.left - reach,
          top: box.top - reach,
          right: box.right + reach,
          bottom: box.bottom + reach,
        };
        owner = el;
        break;
      }
    }
    if (!owner) return -1;
    let cut = Math.max(
      0,
      -ring.left,
      -ring.top,
      ring.right - document.documentElement.clientWidth,
      ring.bottom - document.documentElement.clientHeight,
    );
    for (
      let el = owner.parentElement;
      el && el !== document.documentElement;
      el = el.parentElement
    ) {
      const style = getComputedStyle(el);
      const box = el.getBoundingClientRect();
      if (style.overflowX !== "visible") {
        cut = Math.max(
          cut,
          box.left + px(style.borderLeftWidth) - ring.left,
          ring.right - (box.right - px(style.borderRightWidth)),
        );
      }
      if (style.overflowY !== "visible") {
        cut = Math.max(
          cut,
          box.top + px(style.borderTopWidth) - ring.top,
          ring.bottom - (box.bottom - px(style.borderBottomWidth)),
        );
      }
    }
    return Math.round(cut * 10) / 10;
  });
}

test("Keyboard focus: a ring follows the shape of its control and nothing cuts it, on the row links and the paginator of the investigations table", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  // Narrow enough for the investigations table to scroll sideways.
  await page.setViewportSize({ width: 1024, height: 800 });

  // Row links: the one keyboard target of a row. Neither the scroll region
  // nor the card cuts the ring.
  await page.goto("/investigations");
  const region = page.getByRole("region", { name: "Investigations" });
  const rowLinks = region.locator("a.row-link");
  await expect(rowLinks.first()).toBeVisible();
  await waitForMotionToSettle(page);
  await rowLinks.first().focus();
  await page.keyboard.press("Shift+Tab");
  let linkStops = 0;
  for (let i = 0; i < 8; i++) {
    await page.keyboard.press("Tab");
    // A row that can be cancelled has its button after its link.
    const stop = await page.evaluate(() => {
      const active = document.activeElement;
      return {
        inTable: active?.closest("aqua-investigation-rows-table") !== null,
        isRowLink: active?.matches("a.row-link") ?? false,
      };
    });
    expect(stop.inTable, `tab stop ${i}`).toBe(true);
    if (stop.isRowLink) linkStops += 1;
    expect(await focusRingCut(page), `tab stop ${i}`).toBe(0);
  }
  expect(linkStops).toBeGreaterThanOrEqual(6);

  // The buttons of the paginator under the table, at the foot of the card.
  const controls = page.locator(
    "main mat-paginator button:not([disabled]):not([aria-disabled='true'])",
  );
  const controlCount = await controls.count();
  expect(controlCount).toBeGreaterThanOrEqual(2);
  await controls.first().focus();
  await page.keyboard.press("Shift+Tab");
  for (let i = 0; i < controlCount; i++) {
    await page.keyboard.press("Tab");
    await expect(controls.nth(i)).toBeFocused();
    expect(await focusRingCut(page), `paginator control ${i}`).toBe(0);
  }

  errors.assertClean();
});

test("Keyboard focus: a ring follows the shape of its control and nothing cuts it, on insight row links and a filter chip", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1024, height: 800 });

  // Row links down a long list: the window edge does not cut the ring.
  await page.goto("/insights");
  const rowLinks = page.locator("main a.row-link");
  await expect(rowLinks.first()).toBeVisible();
  await waitForMotionToSettle(page);
  await rowLinks.first().focus();
  await page.keyboard.press("Shift+Tab");
  for (let i = 0; i < 12; i++) {
    await page.keyboard.press("Tab");
    expect(await focusRingCut(page), `insights tab stop ${i}`).toBeLessThan(
      0.5,
    );
  }

  // The label of a header that does not sort is a stop of its own, and its
  // header cell does not cut the ring.
  await page
    .locator("main th aqua-tip-label .aqua-tip-trigger")
    .first()
    .focus();
  const plainHeaderCut = await focusRingCut(page);
  expect(
    plainHeaderCut,
    "ring of a header label is drawn",
  ).toBeGreaterThanOrEqual(0);
  expect(plainHeaderCut, "ring of a header label is whole").toBeLessThan(0.5);

  // A filter chip, the tab stop after the period switch: a pill-shaped
  // ring around the pill.
  const chip = page.getByRole("option", { name: "Not diagnosed" });
  await page
    .getByRole("radiogroup", { name: "Period" })
    .getByRole("radio", { checked: true })
    .focus();
  await page.keyboard.press("Tab");
  await expect(chip).toBeFocused();
  expect(await focusRingCut(page)).toBe(0);
  const chipRing = await chip.evaluate((el) => {
    const indicator = el.querySelector(".mat-focus-indicator") as HTMLElement;
    const ring = getComputedStyle(indicator, "::before");
    return {
      width: ring.borderTopWidth,
      radius: Number.parseFloat(ring.borderTopLeftRadius),
      height: indicator.getBoundingClientRect().height,
    };
  });
  expect(chipRing.width).toBe("3px");
  expect(chipRing.radius).toBeGreaterThanOrEqual(chipRing.height / 2);

  errors.assertClean();
});

test("Keyboard focus: a ring follows the shape of its control and nothing cuts it, on a switch on Configuration", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1024, height: 800 });

  // A switch: the ring is around the track, not around the handle.
  await page.goto("/config");
  const toggle = page.getByRole("switch").first();
  await expect(toggle).toBeVisible();
  await toggle.focus();
  await page.keyboard.press("Shift+Tab");
  await page.keyboard.press("Tab");
  await expect(toggle).toBeFocused();
  const switchRing = await toggle.evaluate((el) => {
    const style = getComputedStyle(el);
    const handle = el.querySelector(".mat-focus-indicator") as HTMLElement;
    return {
      outline: `${style.outlineWidth} ${style.outlineStyle}`,
      offset: style.outlineOffset,
      radius: Number.parseFloat(style.borderTopLeftRadius),
      height: el.getBoundingClientRect().height,
      handleRing: getComputedStyle(handle, "::before").display,
    };
  });
  expect(switchRing.outline).toBe("3px solid");
  expect(switchRing.offset).toBe("2px");
  expect(switchRing.radius).toBeGreaterThanOrEqual(switchRing.height / 2);
  expect(switchRing.handleRing).toBe("none");
  expect(await focusRingCut(page)).toBe(0);

  errors.assertClean();
});

test("Text entry focus: no ring on pointer click, 3px outline on keyboard focus, in ask bar and chat composer", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await page.setViewportSize({ width: 1440, height: 900 });

  await page.goto("/");
  const askInput = page.getByRole("textbox", { name: "Ask AQuA" });
  await askInput.click();
  const askPointer = await page
    .locator("aqua-ask-bar form")
    .evaluate((el) => getComputedStyle(el).outlineStyle);
  expect(askPointer).toBe("none");

  // Move focus away, then reach the ask bar with the keyboard.
  await page.getByRole("link", { name: "Overview" }).focus();
  while (!(await askInput.evaluate((el) => el === document.activeElement))) {
    await page.keyboard.press("Tab");
  }
  const askKeyboard = await page
    .locator("aqua-ask-bar form")
    .evaluate((el) => ({
      style: getComputedStyle(el).outlineStyle,
      width: getComputedStyle(el).outlineWidth,
    }));
  expect(askKeyboard.style).toBe("solid");
  expect(askKeyboard.width).toBe("3px");

  await page.goto("/c");
  const composer = page.locator('textarea[name="chatMessage"]');
  await expect(composer).toBeVisible();
  await composer.click();
  const composerPointer = await page
    .locator("aqua-chat-composer form")
    .evaluate((el) => getComputedStyle(el).outlineStyle);
  expect(composerPointer).toBe("none");

  await page.keyboard.press("Tab");
  await page.keyboard.press("Shift+Tab");
  const composerKeyboard = await page
    .locator("aqua-chat-composer form")
    .evaluate((el) => ({
      style: getComputedStyle(el).outlineStyle,
      width: getComputedStyle(el).outlineWidth,
    }));
  expect(composerKeyboard.style).toBe("solid");
  expect(composerKeyboard.width).toBe("3px");

  errors.assertClean();
});

/** The narrowest region for each column set of the investigations table
 *  (ui/web/DESIGN.md Section 6). */
const INVESTIGATION_COLUMN_SETS: ReadonlyArray<readonly [number, number]> = [
  [1008, 6],
  [856, 5],
  [656, 4],
  [0, 3],
];

/** The columns the rule gives a region of this width. */
function countExpectedColumns(regionWidth: number): number {
  return (
    INVESTIGATION_COLUMN_SETS.find(
      ([minWidth]) => regionWidth >= minWidth,
    )?.[1] ?? 3
  );
}

/**
 * Answers the reads of the list of investigations with settled rows only,
 * and, when asked, with one stalled investigation whose window crosses
 * midnight in front of them: the row that can be cancelled and has the
 * longest window label. The table then holds the same kind of rows whatever
 * the demo runs at this minute.
 */
async function routeInvestigationList(
  page: Page,
  options: { stalled: boolean },
): Promise<void> {
  const started = new Date(Date.now() - 2 * 3_600_000).toISOString();
  const midnight = new Date();
  midnight.setUTCHours(0, 0, 0, 0);
  // A finished investigation of the demo is the template of the stalled one.
  const listResponse = await page.request.get(
    "/api/investigations?status=done&pageSize=1",
  );
  expect(listResponse.ok()).toBeTruthy();
  const template = (
    (await listResponse.json()) as { investigations: Record<string, unknown>[] }
  ).investigations[0];
  expect(template).toBeTruthy();
  const stalledRow = {
    ...template,
    investigation_id: "stalled-for-the-test",
    status: "running",
    trigger_type: "manual",
    created_at: started,
    updated_at: started,
    finished_at: null,
    elapsed_seconds: null,
    window_start: new Date(midnight.getTime() - 6 * 3_600_000).toISOString(),
    window_end: midnight.toISOString(),
    progress: null,
    error: null,
    counters: null,
  };
  const stalled = options.stalled ? [stalledRow] : [];
  await page.route(
    (url) => url.pathname === "/api/investigations",
    async (route) => {
      const url = new URL(route.request().url());
      const response = await route.fetch();
      const body = (await response.json()) as {
        investigations: Record<string, unknown>[];
        total?: number | null;
        next_page_token?: string | null;
      };
      const settled = body.investigations.filter((row) =>
        ["done", "failed", "skipped", "cancelled"].includes(
          String(row["status"]),
        ),
      );
      if ((url.searchParams.get("status") ?? "").includes("running")) {
        await route.fulfill({
          json: {
            investigations: stalled,
            total: stalled.length,
            next_page_token: null,
          },
        });
        return;
      }
      const firstPage = !url.searchParams.get("page");
      await route.fulfill({
        json: {
          ...body,
          investigations: firstPage ? [...stalled, ...settled] : settled,
        },
      });
    },
  );
}

/** Opens Investigations with the navigation rail open or closed. */
async function openInvestigations(
  page: Page,
  width: number,
  railOpen: boolean,
): Promise<void> {
  await page.setViewportSize({ width, height: 900 });
  await page.goto("/investigations");
  await page.evaluate((open) => {
    localStorage.setItem("aqua.rail.expanded", open ? "1" : "0");
  }, railOpen);
  await page.reload();
  await expect(
    page.locator("main aqua-investigation-rows-table tbody tr").first(),
  ).toBeVisible();
  await waitForMotionToSettle(page);
}

/** The widths of the table and its region, its headers, and the window
 *  labels that stand on more than one line. */
async function measureInvestigationsTable(page: Page): Promise<{
  tableWidth: number;
  regionWidth: number;
  headers: string[];
  brokenLabels: number;
  brokenParts: number;
}> {
  return page.locator("main aqua-investigation-rows-table").evaluate((host) => {
    const region = host.querySelector(".table-scroll") as HTMLElement;
    const lineOf = (el: Element) =>
      Number.parseFloat(getComputedStyle(el).lineHeight);
    const isBroken = (el: Element) =>
      el.getBoundingClientRect().height > lineOf(el) * 1.5;
    return {
      tableWidth: region.scrollWidth,
      regionWidth: region.clientWidth,
      headers: [...host.querySelectorAll("thead th")].map((th) =>
        (th.textContent ?? "").replace(/\s+/g, " ").trim(),
      ),
      brokenLabels: [...host.querySelectorAll("a.row-link")].filter(isBroken)
        .length,
      // Each side of the dash of a window label stays on one line.
      brokenParts: [...host.querySelectorAll(".window-part")].filter(isBroken)
        .length,
    };
  });
}

test("The investigations table chooses its columns by the width of its region, so nothing is cut with the navigation open", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await routeInvestigationList(page, { stalled: false });

  const seen = new Map<string, { region: number; columns: number }>();
  for (const [width, railOpen] of [
    [1440, true],
    [1440, false],
    [1280, true],
    [1024, true],
    [1024, false],
    [900, true],
    [768, false],
    [600, false],
  ] as const) {
    await openInvestigations(page, width, railOpen);
    const measured = await measureInvestigationsTable(page);
    const where = `${width}px, navigation ${railOpen ? "open" : "closed"}`;
    expect(measured.tableWidth, `table width at ${where}`).toBeLessThanOrEqual(
      measured.regionWidth,
    );
    // A set is used where it fits with every label on one line.
    expect(measured.brokenLabels, `broken labels at ${where}`).toBe(0);
    expect(measured.headers.length, `columns at ${where}`).toBe(
      countExpectedColumns(measured.regionWidth),
    );
    seen.set(`${width}:${railOpen}`, {
      region: measured.regionWidth,
      columns: measured.headers.length,
    });
  }
  // The same window, two regions: the open navigation takes room from the
  // table, and the table answers with fewer columns.
  const open = seen.get("1024:true");
  const closed = seen.get("1024:false");
  expect(open?.region).toBeLessThan(closed?.region ?? 0);
  expect(open?.columns).toBeLessThan(closed?.columns ?? 0);

  errors.assertClean();
});

test("A row that can be cancelled keeps the columns of the investigations table, with Cancel in its cell of the insights", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  await routeInvestigationList(page, { stalled: true });
  const attention = page
    .getByRole("main")
    .getByRole("region", { name: "Needs attention" });

  for (const [width, railOpen] of [
    [1440, false],
    [1440, true],
    [1024, false],
    [1024, true],
    [768, false],
    [390, false],
  ] as const) {
    await openInvestigations(page, width, railOpen);
    const measured = await measureInvestigationsTable(page);
    const where = `${width}px, navigation ${railOpen ? "open" : "closed"}`;
    // The stalled investigation is a row of the table and can be cancelled.
    await expect(
      page
        .locator("main aqua-investigation-rows-table tbody tr")
        .filter({ hasText: "Stalled" }),
      where,
    ).toHaveCount(1);
    // The columns are those of a table without such a row.
    const columns =
      width < 600 ? 3 : countExpectedColumns(measured.regionWidth);
    expect(measured.headers.length, `columns at ${where}`).toBe(columns);
    expect(measured.headers, where).not.toContain("Actions");
    // The button stands in the cell of the insights: in the sets that have
    // that column.
    const hasInsights = measured.headers.includes("Insights");
    expect(measured.tableWidth, `table width at ${where}`).toBeLessThanOrEqual(
      measured.regionWidth,
    );
    // A label breaks after its dash and nowhere else.
    expect(measured.brokenParts, `broken label parts at ${where}`).toBe(0);
    // "Cancel" stays in the row of "Needs attention" at every width.
    await expect(
      attention.getByRole("button", { name: /^Cancel investigation / }),
      where,
    ).toBeVisible();
    await expect(
      page.locator("main aqua-investigation-rows-table td button"),
      where,
    ).toHaveCount(hasInsights ? 1 : 0);
  }

  // On a phone the supporting line of a row that needs attention wraps
  // instead of being cut after one line.
  const detail = attention.locator(".attention-detail").first();
  await expect(detail).toBeVisible();
  expect(await detail.evaluate((el) => getComputedStyle(el).whiteSpace)).toBe(
    "normal",
  );

  errors.assertClean();
});

test("The metrics table of an investigation chooses its columns by the width of its region, and a cell of names breaks only between names", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  const listResponse = await request.get(
    "/api/investigations?status=done&pageSize=25",
  );
  expect(listResponse.ok()).toBeTruthy();
  const id = (
    (await listResponse.json()) as {
      investigations: {
        investigation_id: string;
        counters?: { trajectories_evaluated?: number } | null;
      }[];
    }
  ).investigations.find(
    (item) => (item.counters?.trajectories_evaluated ?? 0) > 0,
  )?.investigation_id;
  expect(id).toBeTruthy();

  const seen = new Map<string, string[]>();
  for (const [width, railOpen] of [
    [1440, false],
    [1024, true],
    [1024, false],
    [800, true],
    [390, false],
  ] as const) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto(`/investigations/${id}`);
    await page.evaluate((open) => {
      localStorage.setItem("aqua.rail.expanded", open ? "1" : "0");
    }, railOpen);
    await page.reload();
    const table = page.getByRole("main").locator('table[aria-label="Metrics"]');
    await expect(table.locator("tbody tr").first()).toBeVisible();
    // The lines of the last 14 days come with a read of their own.
    await page.waitForLoadState("networkidle");
    await waitForMotionToSettle(page);
    const measured = await table.evaluate((element) => {
      const region = element.parentElement as HTMLElement;
      const names = element.querySelector("td.mat-column-expected .aqua-mono");
      return {
        tableWidth: region.scrollWidth,
        regionWidth: region.clientWidth,
        headers: [...element.querySelectorAll("thead th")].map((th) =>
          (th.textContent ?? "").trim(),
        ),
        // A name is never broken inside: the cell has room for its longest
        // name on one line.
        namesBreakInside: names
          ? getComputedStyle(names).overflowWrap !== "normal" ||
            names.scrollWidth > names.clientWidth + 1
          : false,
      };
    });
    const where = `${width}px, navigation ${railOpen ? "open" : "closed"}`;
    expect(measured.tableWidth, `table width at ${where}`).toBeLessThanOrEqual(
      measured.regionWidth,
    );
    expect(measured.namesBreakInside, `names at ${where}`).toBe(false);
    // The rule of ui/web/DESIGN.md Section 6, by the width of the region.
    const expected =
      width < 600 || measured.regionWidth < 520
        ? 3
        : measured.regionWidth < 848
          ? 5
          : measured.regionWidth < 960
            ? 7
            : 8;
    expect(measured.headers.length, `columns at ${where}`).toBe(expected);
    seen.set(`${width}:${railOpen}`, measured.headers);
  }
  // The same window, two regions: with the navigation open the two widest
  // columns are left out.
  expect(seen.get("1024:false")).toContain("Expects");
  expect(seen.get("1024:true")).not.toContain("Expects");
  // The line of a metric stands after the rate it draws, in the widest set.
  expect(seen.get("1440:false")?.slice(3, 5)).toEqual([
    "Share failed",
    "Last 14 days",
  ]);
  expect(seen.get("1024:false")).not.toContain("Last 14 days");
  expect(seen.get("390:false")).toEqual(["Metric", "Failed", "Passed"]);

  errors.assertClean();
});

test("The New badge of an insight follows its label in the text flow, and the row link keeps its focus ring", async ({
  page,
}) => {
  const errors = trackPageErrors(page);
  for (const width of [1440, 390]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto("/insights");
    const lines = page
      .locator("main aqua-insights-table .label-line")
      .filter({ has: page.locator('[data-presentation="new-badge"]') });
    await expect(lines.first()).toBeVisible();
    await waitForMotionToSettle(page);
    const count = await lines.count();
    for (let index = 0; index < count; index++) {
      const placed = await lines.nth(index).evaluate((element) => {
        const link = element.querySelector("a.row-link") as HTMLElement;
        const badge = element.querySelector(
          '[data-presentation="new-badge"]',
        ) as HTMLElement;
        // The last line box of the label, and the badge.
        const lastLine = [...link.getClientRects()].at(-1) as DOMRect;
        const box = badge.getBoundingClientRect();
        const lineBox = element.getBoundingClientRect();
        const sameLine = box.top < lastLine.bottom && box.bottom > lastLine.top;
        return {
          // Directly after the last word, or at the start of the next line
          // when the last line has no room for it.
          afterLabel: sameLine
            ? box.left >= lastLine.right - 1 && box.left - lastLine.right < 16
            : box.top >= lastLine.bottom - 1 && box.left - lineBox.left < 16,
          // Never cut by the line clamp of the label.
          inside: box.bottom <= lineBox.bottom + 1,
        };
      });
      expect(placed, `row ${index} at ${width}px`).toEqual({
        afterLabel: true,
        inside: true,
      });
    }
  }

  // The line draws the ring of its link: 3px, and nothing cuts it.
  await page.setViewportSize({ width: 1440, height: 900 });
  const link = page.locator("main aqua-insights-table a.row-link").first();
  await link.focus();
  await page.keyboard.press("Shift+Tab");
  await page.keyboard.press("Tab");
  const ring = await link.evaluate((element) => {
    const line = element.closest(".label-line") as HTMLElement;
    const style = getComputedStyle(line);
    return { style: style.outlineStyle, width: style.outlineWidth };
  });
  expect(ring).toEqual({ style: "solid", width: "3px" });

  errors.assertClean();
});

/** Opens a page with the navigation rail open or closed, at a width. */
async function openAt(
  page: Page,
  url: string,
  width: number,
  railOpen: boolean,
): Promise<void> {
  await page.setViewportSize({ width, height: 900 });
  await page.goto(url);
  await page.evaluate((open) => {
    localStorage.setItem("aqua.rail.expanded", open ? "1" : "0");
  }, railOpen);
  await page.reload();
}

/** The widths of a table and its region, and its headers. */
async function measureTable(
  page: Page,
  label: string,
): Promise<{ tableWidth: number; regionWidth: number; headers: string[] }> {
  const table = page.getByRole("main").locator(`table[aria-label="${label}"]`);
  await expect(table.locator("tbody tr").first()).toBeVisible();
  await waitForMotionToSettle(page);
  return table.evaluate((element) => {
    const region = element.parentElement as HTMLElement;
    return {
      tableWidth: region.scrollWidth,
      regionWidth: region.clientWidth,
      headers: [...element.querySelectorAll("thead th")].map((th) =>
        (th.textContent ?? "").replace(/\s+/g, " ").trim(),
      ),
    };
  });
}

const TABLE_LAYOUTS = [
  [1440, false],
  [1024, true],
  [1024, false],
  [900, true],
  [824, true],
  [640, false],
  [390, false],
] as const;

test("The Evidence list of an insight groups by investigation, keeps signals and full text visible at every width without overflow", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  // An insight whose evidence includes sampling signal badges.
  const listResponse = await request.get("/api/insights?pageSize=50");
  expect(listResponse.ok()).toBeTruthy();
  const { insights } = (await listResponse.json()) as {
    insights: { insight_id: string }[];
  };
  let insightId = "";
  for (const insight of insights) {
    await openAt(page, `/insights/${insight.insight_id}`, 1440, false);
    const stream = page
      .getByRole("main")
      .getByRole("region", { name: "Evidence" });
    await expect(
      page
        .getByRole("main")
        .locator(
          '[role="region"][aria-label="Evidence"] li.evidence-item, .evidence-bare, aqua-section-sheet .aqua-empty-line',
        )
        .first(),
    ).toBeVisible();
    if (
      (await stream.count()) > 0 &&
      (await stream.locator(".signal-pill").count()) > 0
    ) {
      insightId = insight.insight_id;
      break;
    }
  }
  expect(insightId).toBeTruthy();

  for (const [width, railOpen] of TABLE_LAYOUTS) {
    await openAt(page, `/insights/${insightId}`, width, railOpen);
    const where = `${width}px, navigation ${railOpen ? "open" : "closed"}`;
    const stream = page
      .getByRole("main")
      .getByRole("region", { name: "Evidence" });
    // Investigation group header, finding text, trajectory link, and signal
    // badges stay visible at every width, including 390px phones.
    await expect(
      stream.locator(".evidence-group-head").first(),
      where,
    ).toBeVisible();
    await expect(
      stream.locator("li.evidence-item .evidence-conv").first(),
      where,
    ).toBeVisible();
    await expect(stream.locator(".signal-pill").first(), where).toBeVisible();
    const overflow = await page.evaluate(
      () => document.documentElement.scrollWidth - window.innerWidth,
    );
    expect(overflow, `horizontal overflow at ${where}`).toBe(0);
  }

  // No row repeats the sentence about a text that was not kept.
  await expect(page.getByRole("main")).not.toContainText(
    "No finding text was kept for this trajectory.",
  );

  errors.assertClean();
});

test("The insights of an investigation stand in the table of the Insights page, and it fits its region at every width", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  const listResponse = await request.get(
    "/api/investigations?status=done&pageSize=25",
  );
  expect(listResponse.ok()).toBeTruthy();
  const id = (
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
  expect(id).toBeTruthy();
  const label = "Insights seen in this investigation";

  for (const [width, railOpen] of TABLE_LAYOUTS) {
    await openAt(page, `/investigations/${id}`, width, railOpen);
    const measured = await measureTable(page, label);
    const where = `${width}px, navigation ${railOpen ? "open" : "closed"}`;
    expect(measured.tableWidth, `table width at ${where}`).toBeLessThanOrEqual(
      measured.regionWidth,
    );
    // The columns of the Insights page: "Sub-agent" only when the rows
    // name their agent, one number column, and the state of the diagnosis.
    expect(
      measured.headers.filter((header) => header !== "Sub-agent"),
      `columns at ${where}`,
    ).toEqual([
      "Insight",
      "Age",
      expect.stringMatching(/^(Impact|Trajectories evaluated)$/),
      "Diagnosis",
    ]);
  }
  await expect(
    page
      .getByRole("main")
      .locator(`aqua-insights-table table[aria-label="${label}"]`),
  ).toHaveCount(1);

  errors.assertClean();
});

test("The button under the Evidence table starts flush with the sentence above it when it wraps", async ({
  page,
  request,
}) => {
  const errors = trackPageErrors(page);
  const listResponse = await request.get("/api/insights?pageSize=50");
  expect(listResponse.ok()).toBeTruthy();
  const { insights } = (await listResponse.json()) as {
    insights: { insight_id: string }[];
  };
  // An insight with more rows than the table shows at first.
  await page.setViewportSize({ width: 390, height: 844 });
  const button = page.getByRole("main").locator(".evidence-foot > button");
  let found = false;
  for (const insight of insights) {
    await page.goto(`/insights/${insight.insight_id}`);
    await expect(
      page
        .getByRole("main")
        .locator(".evidence-foot, .aqua-empty-line")
        .first(),
    ).toBeVisible();
    if ((await button.count()) > 0) {
      found = true;
      break;
    }
  }
  expect(found, "an insight whose Evidence table has more rows").toBe(true);
  await waitForMotionToSettle(page);

  const placed = await page
    .getByRole("main")
    .locator(".evidence-foot")
    .evaluate((foot) => {
      const note = foot.querySelector(".evidence-note") as HTMLElement;
      const action = foot.querySelector("button") as HTMLElement;
      const text = document.createRange();
      text.selectNodeContents(note);
      const label = (
        action.querySelector(".mdc-button__label") ?? action
      ).getBoundingClientRect();
      return {
        wrapped: label.top >= text.getBoundingClientRect().bottom - 1,
        offset: Math.round(label.left - text.getBoundingClientRect().left),
      };
    });
  // On a phone the sentence fills the line and the button stands under it.
  expect(placed).toEqual({ wrapped: true, offset: 0 });

  errors.assertClean();
});
