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
import { expect, test } from "@playwright/test";
import { AXE_TAGS } from "./helpers/axe";
import { trackPageErrors } from "./helpers/mock-stack";
import { waitForMotionToSettle } from "./helpers/motion";

test.describe("Accessibility modes: forced-colors, focus rings, reduced motion", () => {
  test("selected segment keeps a visible border in forced-colors mode", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await page.emulateMedia({ forcedColors: "active" });

    await page.goto("/");
    const main = page.getByRole("main");
    const group = main.getByRole("radiogroup", { name: "Period" });
    await expect(group).toBeVisible();

    const selected = group.locator('button[aria-checked="true"]').first();
    const unselected = group.locator('button[aria-checked="false"]').first();
    await expect(selected).toBeVisible();
    await expect(unselected).toBeVisible();

    const styles = await Promise.all([
      selected.evaluate((el) => {
        const s = getComputedStyle(el);
        return {
          outlineWidth: Number.parseFloat(s.outlineWidth) || 0,
          outlineStyle: s.outlineStyle,
        };
      }),
      unselected.evaluate((el) => {
        const s = getComputedStyle(el);
        return {
          outlineWidth: Number.parseFloat(s.outlineWidth) || 0,
          outlineStyle: s.outlineStyle,
        };
      }),
    ]);

    expect(styles[0].outlineWidth).toBeGreaterThanOrEqual(2);
    expect(styles[0].outlineStyle).toBe("solid");
    expect(styles[1].outlineStyle).toBe("none");

    errors.assertClean();
  });

  test("reduced motion stops movement and keeps fades and color eases", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await page.emulateMedia({ reducedMotion: "reduce" });

    await page.goto("/");
    await expect(page.getByRole("main")).toBeVisible();
    await expect(
      page.getByRole("heading", { name: "Overview", level: 1 }),
    ).toBeVisible();

    const measured = await page.evaluate(() => {
      const toMs = (raw: string): number =>
        Math.max(
          0,
          ...raw.split(",").map((token) => {
            const t = token.trim();
            const ms = t.endsWith("ms")
              ? Number.parseFloat(t)
              : Number.parseFloat(t) * 1000;
            return Number.isFinite(ms) ? ms : 0;
          }),
        );
      const moves =
        /\b(all|transform|translate|scale|rotate|width|height|inset|top|right|bottom|left|margin|padding|grid-template|flex)\b/;

      // Elements that would animate a property that moves or resizes them.
      const movingTransitions: string[] = [];
      for (const el of document.querySelectorAll("body *")) {
        const style = getComputedStyle(el);
        if (toMs(style.transitionDuration) <= 1) continue;
        if (moves.test(style.transitionProperty)) {
          movingTransitions.push(
            `${el.tagName.toLowerCase()}.${String(el.className)}: ${style.transitionProperty}`,
          );
        }
      }

      // Running animations whose keyframes move the element.
      const movingAnimations: string[] = [];
      for (const animation of document.getAnimations()) {
        const effect = animation.effect;
        if (!(effect instanceof KeyframeEffect)) continue;
        if ((effect.getComputedTiming().duration as number) <= 1) continue;
        for (const frame of effect.getKeyframes()) {
          const transform = String(frame["transform"] ?? "none");
          if (
            !/^(none|scale\(1\)|translateY\(0px\) scale\(1\))$/.test(transform)
          ) {
            movingAnimations.push(transform);
          }
        }
      }

      const root = getComputedStyle(document.documentElement);
      const rail = document.querySelector(
        'nav[aria-label="Primary navigation"]',
      ) as HTMLElement;
      const railRow = rail.querySelector("a.aqua-rail-row") as HTMLElement;
      const iconButton = rail.querySelector(
        'button[aria-label="Appearance settings"]',
      ) as HTMLElement;
      return {
        distance: root.getPropertyValue("--app-motion-distance-small").trim(),
        fadeScale: root.getPropertyValue("--app-motion-fade-scale").trim(),
        railTransitionMs: toMs(getComputedStyle(rail).transitionDuration),
        rowEaseMs: toMs(getComputedStyle(railRow).transitionDuration),
        rowEaseProperty: getComputedStyle(railRow).transitionProperty,
        buttonEaseMs: toMs(getComputedStyle(iconButton).transitionDuration),
        movingTransitions,
        movingAnimations,
      };
    });

    // 1. Movement stops: the motion distances rest at 0 and the fade scale at
    //    1, the rail changes width in one step, and nothing animates a
    //    property that moves or resizes it.
    expect(measured.distance).toBe("0px");
    expect(measured.fadeScale).toBe("1");
    expect(measured.railTransitionMs).toBeLessThanOrEqual(1);
    expect(measured.movingTransitions).toEqual([]);
    expect(measured.movingAnimations).toEqual([]);

    // 2. State changes still ease: a rail row and a button keep their color
    //    transitions.
    expect(measured.rowEaseProperty).toBe("background-color");
    expect(measured.rowEaseMs).toBeGreaterThan(100);
    expect(measured.buttonEaseMs).toBeGreaterThan(100);

    // 3. Fades stay: a menu fades in over the medium duration and does not
    //    scale while it does.
    await page.getByRole("button", { name: "Appearance settings" }).click();
    const panel = page.locator(".mat-mdc-menu-panel");
    await expect(panel).toBeVisible();
    const fade = await panel.evaluate((el) => ({
      transform: getComputedStyle(el).transform,
      animations: el.getAnimations().map((animation) => ({
        name: (animation as CSSAnimation).animationName,
        duration: animation.effect?.getComputedTiming().duration,
      })),
    }));
    expect(fade.animations).toContainEqual({
      name: "aqua-overlay-enter",
      duration: 400,
    });
    expect(["none", "matrix(1, 0, 0, 1, 0, 0)"]).toContain(fade.transform);
    await page.keyboard.press("Escape");
    await expect(panel).toBeHidden();

    errors.assertClean();
  });

  test("routes set document titles, Back restores the scroll position, an unknown route shows Page not found, and /dev/gallery passes axe", async ({
    page,
  }) => {
    const errors = trackPageErrors(page);
    await page.goto("/");
    await expect(page).toHaveTitle("Overview · AQuA");

    // Document scroll + Back restores scroll position.
    await page.setViewportSize({ width: 1440, height: 700 });
    await page.goto("/investigations");
    await expect(page).toHaveTitle("Investigations · AQuA");
    await expect(page.locator("table tbody tr").first()).toBeVisible();
    await expect
      .poll(() =>
        page.evaluate(
          () => document.documentElement.scrollHeight - window.innerHeight,
        ),
      )
      .toBeGreaterThan(320);
    await page.evaluate(() => window.scrollTo(0, 320));
    await expect
      .poll(() => page.evaluate(() => window.scrollY))
      .toBeGreaterThan(200);

    await page
      .getByRole("navigation", { name: "Primary navigation" })
      .getByRole("link", { name: "Insights" })
      .click();
    await expect(page).toHaveTitle("Insights · AQuA");
    await page.goBack();
    await expect(page).toHaveTitle("Investigations · AQuA");
    await expect
      .poll(() => page.evaluate(() => window.scrollY))
      .toBeGreaterThan(150);

    // Unknown route shows real NotFound page instead of redirecting silently.
    await page.goto("/no-such-route-xyz");
    await expect(page).toHaveTitle("Page not found · AQuA");
    await expect(
      page.getByRole("heading", { name: "Page not found", level: 1 }),
    ).toBeVisible();

    // Design kit gallery renders with zero axe violations in light & dark modes.
    for (const theme of ["light", "dark"] as const) {
      await page.emulateMedia({ colorScheme: theme });
      await page.goto("/dev/gallery");
      await page.evaluate((t) => localStorage.setItem("aqua.theme", t), theme);
      await page.reload();
      await expect(
        page.getByRole("heading", { name: "Design kit gallery", level: 1 }),
      ).toBeVisible();
      await waitForMotionToSettle(page);
      const axe = await new AxeBuilder({ page }).withTags(AXE_TAGS).analyze();
      expect(axe.violations).toEqual([]);
    }

    errors.assertClean();
  });
});
