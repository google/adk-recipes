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

/**
 * Resolves Angular Material design tokens to computed values in a browser, so
 * two themes can be compared value by value. Shared by the rendered theme
 * contract test and the maintainers' tool that writes its expected values.
 */

/** Families under which the font packages register the design system faces. */
export const FAMILY_ALIASES: Record<string, string> = {
  "Google Sans Flex Variable": "Google Sans Flex",
  // The same typeface, loaded from the file that carries the roundness axis.
  "Google Sans Flex Display": "Google Sans Flex",
  "Google Sans Code Variable": "Google Sans Code",
};

/**
 * The fallback each Material component stylesheet carries for its tokens
 * (`var(--mat-x, <fallback>)`): what a component renders with when the theme
 * does not set the token.
 */
export function readMaterialFallbacks(webRoot: string): Record<string, string> {
  const dir = path.join(
    webRoot,
    "node_modules",
    "@angular",
    "material",
    "fesm2022",
  );
  const fallbacks: Record<string, string> = {};
  for (const file of fs.readdirSync(dir)) {
    if (!file.endsWith(".mjs")) continue;
    const text = fs.readFileSync(path.join(dir, file), "utf8");
    const pattern = /var\((--mat-[a-z0-9-]+),\s*/g;
    for (let m = pattern.exec(text); m; m = pattern.exec(text)) {
      let depth = 1;
      let i = pattern.lastIndex;
      while (i < text.length && depth > 0) {
        if (text[i] === "(") depth++;
        else if (text[i] === ")") depth--;
        i++;
      }
      const name = m[1] ?? "";
      if (!(name in fallbacks)) {
        fallbacks[name] = text.slice(pattern.lastIndex, i - 1).trim();
      }
    }
  }
  return fallbacks;
}

export interface ResolvedToken {
  kind: string;
  value: string;
}

/**
 * Runs in the page. A token is typed by the first property whose grammar
 * accepts its fully substituted text, then normalised through that property's
 * computed value. Nothing is inferred from how the page looks.
 */
export function resolveTokensInPage(input: {
  names: string[];
  fallbacks: Record<string, string>;
  aliases: Record<string, string>;
}): Record<string, ResolvedToken> {
  const root = document.documentElement;
  const probe = document.createElement("div");
  document.body.appendChild(probe);
  const out: Record<string, ResolvedToken> = {};

  // color(srgb r g b / a) and rgba() are one colour in two notations.
  const srgb = (value: string): string =>
    value.replace(
      /color\(srgb ([\d.]+) ([\d.]+) ([\d.]+)(?: \/ ([\d.]+))?\)/g,
      (_all, r: string, g: string, b: string, a?: string) => {
        const c = [r, g, b].map((x) => Math.round(Number(x) * 255)).join(", ");
        return a === undefined ? `rgb(${c})` : `rgba(${c}, ${Number(a)})`;
      },
    );
  // The theme may add a fallback stack; only the primary family is compared.
  const primary = (stack: string): string => {
    const first = (stack.split(",")[0] ?? "")
      .trim()
      .replace(/^["']|["']$/g, "");
    return input.aliases[first] ?? first;
  };
  const kinds: Array<[string, string]> = [
    ["color", "color"],
    ["length", "margin-left"],
    ["radius", "border-radius"],
    ["shadow", "box-shadow"],
    ["time", "transition-duration"],
    ["number", "flex-grow"],
  ];
  const substituted = (name: string): string => {
    const own = getComputedStyle(root).getPropertyValue(name).trim();
    if (own !== "") return own;
    const fallback = input.fallbacks[name];
    if (fallback === undefined) return "";
    root.style.setProperty("--aqua-token-probe", fallback);
    const value = getComputedStyle(root)
      .getPropertyValue("--aqua-token-probe")
      .trim();
    root.style.removeProperty("--aqua-token-probe");
    return value;
  };

  for (const name of input.names) {
    const raw = substituted(name);
    if (raw === "") {
      out[name] = { kind: "unset", value: "" };
      continue;
    }
    let resolved: ResolvedToken | undefined;
    for (const [kind, prop] of kinds) {
      if (!CSS.supports(prop, raw)) continue;
      // A fixed text colour, so values that fall back to currentColor compare
      // equal in every theme.
      probe.style.cssText = "color: rgb(1, 2, 3)";
      probe.style.setProperty(prop, raw);
      resolved = {
        kind,
        value: srgb(getComputedStyle(probe).getPropertyValue(prop)),
      };
      break;
    }
    if (!resolved && CSS.supports("font", raw)) {
      probe.style.cssText = "";
      probe.style.setProperty("font", raw);
      const cs = getComputedStyle(probe);
      resolved = {
        kind: "font",
        value: [
          cs.fontWeight,
          cs.fontSize,
          cs.lineHeight,
          primary(cs.fontFamily),
        ].join(" | "),
      };
    }
    if (!resolved && CSS.supports("font-family", raw)) {
      probe.style.cssText = "";
      probe.style.setProperty("font-family", raw);
      resolved = {
        kind: "family",
        value: primary(getComputedStyle(probe).fontFamily),
      };
    }
    out[name] = resolved ?? {
      kind: "raw",
      value: raw.replace(/\s+/g, " ").replace(/"/g, "'"),
    };
  }
  probe.remove();
  return out;
}
