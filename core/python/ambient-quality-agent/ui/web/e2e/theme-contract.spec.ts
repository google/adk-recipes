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

import fs from "node:fs";
import path from "node:path";
import { expect, test } from "@playwright/test";
import { trackPageErrors } from "./helpers/mock-stack";
import {
  FAMILY_ALIASES,
  readMaterialFallbacks,
  resolveTokensInPage,
} from "./helpers/token-probe";

const WEB_ROOT = path.resolve(__dirname, "..");
const EXPECTED_TOKENS = (
  JSON.parse(
    fs.readFileSync(
      path.join(__dirname, "fixtures", "theme-expected.json"),
      "utf8",
    ),
  ) as { tokens: Record<string, string | [string, string]> }
).tokens;

interface Rgb {
  r: number;
  g: number;
  b: number;
  a: number;
}

function parseRgb(input: string): Rgb {
  const m =
    /rgba?\(\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)(?:\s*,\s*([\d.]+))?\s*\)/i.exec(
      input,
    );
  if (!m) throw new Error(`Could not parse computed RGB color: ${input}`);
  return {
    r: Number(m[1]),
    g: Number(m[2]),
    b: Number(m[3]),
    a: m[4] === undefined ? 1 : Number(m[4]),
  };
}

function composite(fg: Rgb, bg: Rgb): Rgb {
  return {
    r: fg.r * fg.a + bg.r * (1 - fg.a),
    g: fg.g * fg.a + bg.g * (1 - fg.a),
    b: fg.b * fg.a + bg.b * (1 - fg.a),
    a: 1,
  };
}

function luminance(c: Rgb): number {
  const [r = 0, g = 0, b = 0] = [c.r, c.g, c.b].map((n) => {
    const s = n / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(fg: Rgb, bg: Rgb): number {
  const l1 = luminance(composite(fg, bg));
  const l2 = luminance(bg);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

test.describe("Rendered browser theme & accessibility contract", () => {
  for (const theme of ["light", "dark"] as const) {
    test(`resolves every Angular Material token to the design-system value in ${theme} mode`, async ({
      page,
    }) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.emulateMedia({ colorScheme: theme });
      await page.goto("/dev/gallery");
      await page.evaluate((t) => localStorage.setItem("aqua.theme", t), theme);
      await page.reload();
      await expect(
        page.getByRole("heading", { name: "Design kit gallery", level: 1 }),
      ).toBeVisible();

      const names = Object.keys(EXPECTED_TOKENS);
      expect(names.length).toBeGreaterThan(1000);
      const resolved = await page.evaluate(resolveTokensInPage, {
        names,
        fallbacks: readMaterialFallbacks(WEB_ROOT),
        aliases: FAMILY_ALIASES,
      });

      const mismatches: string[] = [];
      for (const name of names) {
        const entry = EXPECTED_TOKENS[name];
        const expected = Array.isArray(entry)
          ? entry[theme === "light" ? 0 : 1]
          : entry;
        const actual = resolved[name]?.value;
        if (actual !== expected) {
          mismatches.push(`${name}: expected ${expected}, got ${actual}`);
        }
      }
      expect(mismatches).toEqual([]);
    });

    test(`verifies rendered root size, theme roles, link/code/hover-status/segment contrast, and 52px rail in ${theme} mode`, async ({
      page,
    }) => {
      const errors = trackPageErrors(page);
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.emulateMedia({ colorScheme: theme });
      await page.goto("/dev/gallery");
      await page.evaluate((t) => {
        localStorage.setItem("aqua.theme", t);
        // Start from the collapsed rail; a wide window expands it by default.
        localStorage.setItem("aqua.rail.expanded", "0");
      }, theme);
      await page.reload();

      const h1 = page.getByRole("heading", {
        name: "Design kit gallery",
        level: 1,
      });
      await expect(h1).toBeVisible();

      const measured = await page.evaluate(() => {
        const probeColor = (expr: string): string => {
          const el = document.createElement("span");
          el.style.color = expr;
          document.body.appendChild(el);
          const resolved = getComputedStyle(el).color;
          el.remove();
          return resolved;
        };

        const htmlStyle = getComputedStyle(document.documentElement);
        const bodyStyle = getComputedStyle(document.body);
        const h1Style = getComputedStyle(
          document.querySelector("main h1") as HTMLElement,
        );

        const cta = Array.from(document.querySelectorAll("main button")).find(
          (el) => el.textContent?.trim() === "Primary action",
        ) as HTMLElement;
        const ctaStyle = getComputedStyle(cta);
        const ctaLabelStyle = getComputedStyle(
          (cta.querySelector(".mdc-button__label") as HTMLElement | null) ??
            cta,
        );

        const link = document.querySelector(
          "aqua-markdown a",
        ) as HTMLAnchorElement;
        const linkStyle = getComputedStyle(link);

        const codeShell = document.querySelector(
          "aqua-code .code-shell",
        ) as HTMLElement;
        const codeShellStyle = getComputedStyle(codeShell);
        const codeTokenColors = Array.from(
          document.querySelectorAll("aqua-code .token"),
        ).map((el) => getComputedStyle(el).color);

        const card = document.querySelector("mat-card.sheet") as HTMLElement;
        const cardStyle = getComputedStyle(card);
        const cardShadow = cardStyle.boxShadow;
        const cardRadius = cardStyle.borderTopLeftRadius;

        const selectedSeg = document.querySelector(
          "mat-button-toggle.mat-button-toggle-checked",
        ) as HTMLElement;
        // The pill that marks the selected segment is drawn by the group.
        const selectedSegStyle = getComputedStyle(
          selectedSeg.closest("mat-button-toggle-group") as HTMLElement,
          "::before",
        );
        const selectedSegBtn =
          (selectedSeg.querySelector("button") as HTMLElement | null) ??
          selectedSeg;
        const selectedSegBtnStyle = getComputedStyle(selectedSegBtn);
        const unselectedSegBtn = document.querySelector(
          "mat-button-toggle:not(.mat-button-toggle-checked) button",
        ) as HTMLElement | null;

        const firstCell = document.querySelector(
          "table.mat-mdc-table td.mat-mdc-cell",
        ) as HTMLElement | null;
        const firstCellBg = firstCell
          ? getComputedStyle(firstCell).backgroundColor
          : "";

        const statusRows = Array.from(
          document.querySelectorAll(
            'table.mat-mdc-table aqua-status-display .status[data-presentation="warning"], table.mat-mdc-table aqua-status-display .status[data-presentation="error"]',
          ),
        ).map((el) => ({
          presentation: el.getAttribute("data-presentation"),
          color: getComputedStyle(el).color,
        }));

        const rail = document.querySelector(
          'nav[aria-label="Primary navigation"]',
        ) as HTMLElement;
        const railWidthCollapsed = Math.round(
          rail.getBoundingClientRect().width,
        );

        return {
          rootFontSize: htmlStyle.fontSize,
          scrollPaddingTop: Number.parseFloat(htmlStyle.scrollPaddingTop) || 0,
          bodyFontSize: bodyStyle.fontSize,
          h1FontSize: h1Style.fontSize,
          surface: probeColor("var(--mat-sys-surface)"),
          surfaceBright: probeColor("var(--mat-sys-surface-bright)"),
          surfaceDim: probeColor("var(--mat-sys-surface-dim)"),
          primary: probeColor("var(--mat-sys-primary)"),
          secondary: probeColor("var(--mat-sys-secondary)"),
          outline: probeColor("var(--mat-sys-outline)"),
          stateHover: probeColor("var(--app-state-hover)"),
          ctaBg: ctaStyle.backgroundColor,
          ctaColor: ctaStyle.color,
          ctaFvs: ctaLabelStyle.fontVariationSettings,
          linkColor: linkStyle.color,
          codeBg: codeShellStyle.backgroundColor,
          codeFg: codeShellStyle.color,
          codeTokenColors,
          cardShadow,
          cardRadius,
          selectedSegBg: selectedSegStyle.backgroundColor,
          selectedSegShadow: selectedSegStyle.boxShadow,
          selectedSegWeight: Number(selectedSegBtnStyle.fontWeight) || 0,
          unselectedSegWeight: unselectedSegBtn
            ? Number(getComputedStyle(unselectedSegBtn).fontWeight) || 0
            : -1,
          firstCellBg,
          statusRows,
          railWidthCollapsed,
        };
      });

      // 1. Root font size MUST be 16px (never scaled to 15px or 14px),
      //    so body-m renders at 15px and headline-m h1 renders at 24px,
      //    with 16px of anchor scroll padding (no top bar at this width) and
      //    condensed button width axis.
      expect(measured.rootFontSize).toBe("16px");
      expect(measured.bodyFontSize).toBe("15px");
      expect(measured.h1FontSize).toBe("24px");
      expect(measured.scrollPaddingTop).toBe(16);
      expect(measured.ctaFvs).toContain("wdth");
      expect(measured.ctaFvs).toContain("92");

      // 2. Canonical theme roles: --mat-sys-primary is #3186ff;
      //    filled CTA uses --mat-sys-secondary (#9dd2ff light / #1f3b9b dark).
      expect(measured.primary).toBe("rgb(49, 134, 255)");
      const expectedCtaBg =
        theme === "light" ? "rgb(157, 210, 255)" : "rgb(31, 59, 155)";
      const expectedSurfaceBright =
        theme === "light" ? "rgb(255, 255, 255)" : "rgb(34, 34, 34)";
      expect(measured.ctaBg).toBe(expectedCtaBg);
      expect(
        contrast(parseRgb(measured.ctaColor), parseRgb(measured.ctaBg)),
      ).toBeGreaterThanOrEqual(4.5);

      // 3. Rendered inline link passes >= 4.5:1 against surface-bright AND
      //    against an 8% hovered row.
      const brightRgb = parseRgb(expectedSurfaceBright);
      const hoveredRowRgb = composite(parseRgb(measured.stateHover), brightRgb);
      expect(
        contrast(parseRgb(measured.linkColor), brightRgb),
      ).toBeGreaterThanOrEqual(4.5);
      expect(
        contrast(parseRgb(measured.linkColor), hoveredRowRgb),
      ).toBeGreaterThanOrEqual(4.5);

      // 4. Rendered dark code block matches the design-system dark code palette
      //    (#141414 / #171717) and every syntax token passes >= 4.5:1.
      const expectedCodeBg =
        theme === "light" ? "rgb(20, 20, 20)" : "rgb(23, 23, 23)";
      expect(measured.codeBg).toBe(expectedCodeBg);
      expect(measured.codeTokenColors.length).toBeGreaterThan(0);
      const codeBgRgb = parseRgb(measured.codeBg);
      expect(
        contrast(parseRgb(measured.codeFg), codeBgRgb),
      ).toBeGreaterThanOrEqual(4.5);
      for (const tokColor of new Set(measured.codeTokenColors)) {
        expect(
          contrast(parseRgb(tokColor), codeBgRgb),
          `${theme} code token ${tokColor} on ${measured.codeBg}`,
        ).toBeGreaterThanOrEqual(4.5);
      }

      // 5. Flat in-page sheet carries a quiet 1px inset hairline (shadows stay
      //    reserved for floating overlays) and 16px corners. The pill under the
      //    selected segment is surface-bright with no shadow or ring, and the
      //    selected label keeps the font weight of its neighbours, so labels do
      //    not move when the selection changes. Table cells stay transparent so
      //    row hover never paints twice.
      expect(measured.cardShadow).toContain("inset");
      expect(measured.cardRadius).toBe("16px");
      expect(measured.selectedSegBg).toBe(expectedSurfaceBright);
      expect(measured.selectedSegShadow).toBe("none");
      expect(measured.selectedSegWeight).toBe(measured.unselectedSegWeight);
      expect(measured.firstCellBg).toBe("rgba(0, 0, 0, 0)");

      // 6. Status text in table rows passes >= 4.5:1 even under 8% row hover.
      expect(measured.statusRows.length).toBeGreaterThan(0);
      for (const row of measured.statusRows) {
        expect(
          contrast(parseRgb(row.color), hoveredRowRgb),
          `${theme} ${row.presentation} status ${row.color} on hovered row`,
        ).toBeGreaterThanOrEqual(4.5);
      }

      // 7. Collapsible navigation rail is 52px collapsed and expands to 288px.
      expect(measured.railWidthCollapsed).toBe(52);
      const expandBtn = page.getByRole("button", { name: "Expand navigation" });
      await expandBtn.click();
      await expect(
        page.getByRole("button", { name: "Collapse navigation" }),
      ).toBeVisible();
      await expect
        .poll(() =>
          page.evaluate(() =>
            Math.round(
              (
                document.querySelector(
                  'nav[aria-label="Primary navigation"]',
                ) as HTMLElement
              ).getBoundingClientRect().width,
            ),
          ),
        )
        .toBe(288);

      errors.assertClean();
    });
  }
});
