// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { fileURLToPath } from "node:url";
import {
  buildShapeGeometry,
  CANONICAL_SHAPES,
  CANONICAL_STICKERS,
  CANONICAL_TEXTFIELD_VARIANTS,
  clampRotation,
  isLinearShape,
  resolveFontSizeToken,
  resolveShapeName,
  resolveStickerName,
  resolveTextFieldVariant,
  sanitizeCssColor,
  shapeFillStyle,
  STICKER_CATALOG,
  type StickerName,
} from "./overlay_primitives.ts";

test("all 24 stickers have backing silhouettes and foreground parts", () => {
  const names = Object.keys(STICKER_CATALOG) as StickerName[];
  assert.equal(names.length, 24);
  assert.deepEqual(names, [...CANONICAL_STICKERS]);
  for (const name of names) {
    const def = STICKER_CATALOG[name];
    assert.equal(def.name, name);
    assert.ok(def.backing.length >= 1, `${name} missing backing`);
    assert.ok(def.parts.length >= 1, `${name} missing parts`);
    assert.equal(resolveStickerName(name), name);
  }
  assert.equal(resolveStickerName("thumbs - up"), "thumbs_up");
  assert.equal(resolveStickerName("unknown-sticker"), "star");
});

test("all 20 shapes build valid SVG paths and non-empty bounds", () => {
  assert.equal(CANONICAL_SHAPES.length, 20);
  const sx = (n: number) => (n / 1000) * 1000;
  const sy = (n: number) => (n / 1000) * 600;

  for (const sh of CANONICAL_SHAPES) {
    assert.equal(resolveShapeName(sh), sh);
    const g = buildShapeGeometry(
      {
        id: `s-${sh}`,
        kind: "shape",
        shape: sh,
        x: 200,
        y: 200,
        w: 120,
        h: 90,
      },
      sx,
      sy,
    );
    assert.equal(g.shape, sh);
    assert.equal(g.isLinear, isLinearShape(sh));
    assert.ok(g.paths.length >= 1, `${sh} produced no paths`);
    for (const p of g.paths) {
      assert.ok(p.startsWith("M "), `${sh} path should start with M: ${p}`);
    }
    assert.ok(g.bounds.w > 0 && g.bounds.h > 0, `${sh} bounds invalid`);
    if (sh === "double_arrow") {
      assert.equal(g.arrowHeads.length, 2);
    }
  }

  assert.equal(resolveShapeName("double - arrow"), "double_arrow");
  assert.equal(
    shapeFillStyle(
      { id: "1", kind: "shape", x: 0, y: 0, fill: "none" },
      "#3b82f6",
      true,
    ).fill,
    "none",
  );
  assert.equal(
    shapeFillStyle(
      { id: "2", kind: "shape", x: 0, y: 0, fill: "#22c55e" },
      "#3b82f6",
      true,
    ).fill,
    "#22c55e",
  );
});

test("textfield variants, font sizes, rotation, and CSS color sanitization", () => {
  assert.equal(CANONICAL_TEXTFIELD_VARIANTS.length, 9);
  for (const v of CANONICAL_TEXTFIELD_VARIANTS) {
    assert.equal(resolveTextFieldVariant(v), v);
  }
  assert.equal(resolveTextFieldVariant("nope"), "box");

  assert.equal(resolveFontSizeToken("xl"), "xl");
  assert.equal(resolveFontSizeToken("SM"), "sm");
  assert.equal(resolveFontSizeToken("huge"), "md");

  assert.equal(clampRotation(240), 180);
  assert.equal(clampRotation(-999), -180);
  assert.equal(clampRotation(Number.NaN), 0);
  assert.equal(clampRotation(-12.5), -12.5);

  // CSS color injection guard (B1).
  assert.equal(sanitizeCssColor("#3b82f6"), "#3b82f6");
  assert.equal(
    sanitizeCssColor("rgba(15, 23, 42, 0.88)"),
    "rgba(15, 23, 42, 0.88)",
  );
  assert.equal(sanitizeCssColor("none", true), "none");
  assert.equal(sanitizeCssColor("none", false), "");
  assert.equal(sanitizeCssColor("#000; position:fixed; inset:0"), "");
  assert.equal(
    sanitizeCssColor("red; background-image:url(data:image/png;base64,AA==)"),
    "",
  );
  assert.equal(sanitizeCssColor("expression(alert(1))"), "");
  assert.equal(
    shapeFillStyle(
      { id: "3", kind: "shape", x: 0, y: 0, fill: "red; position:fixed" },
      "#3b82f6",
      true,
    ).fill,
    "#3b82f6",
  );
});

test("Go and TypeScript canonical sticker, shape, and textfield catalogs match 1:1", () => {
  const goSrc = readFileSync(
    fileURLToPath(
      new URL("../../../internal/overlays/primitives.go", import.meta.url),
    ),
    "utf8",
  );
  assert.ok(
    goSrc.includes("//go:embed catalog.json"),
    "primitives.go must embed canonical catalog.json",
  );
  assert.equal(
    /var\s+Canonical(?:Stickers|Shapes|TextFieldVariants)\s*=\s*\[\]string\{/.test(
      goSrc,
    ),
    false,
  );

  const rawCatalog = JSON.parse(
    readFileSync(
      fileURLToPath(
        new URL("../../../internal/overlays/catalog.json", import.meta.url),
      ),
      "utf8",
    ),
  ) as {
    stickers: { name: string; accent: string }[];
    shapes: { name: string }[];
    textFields: { name: string }[];
  };
  assert.deepEqual(
    [...CANONICAL_STICKERS],
    rawCatalog.stickers.map((s) => s.name),
  );
  assert.deepEqual(
    [...CANONICAL_SHAPES],
    rawCatalog.shapes.map((s) => s.name),
  );
  assert.deepEqual(
    [...CANONICAL_TEXTFIELD_VARIANTS],
    rawCatalog.textFields.map((v) => v.name),
  );
  for (const s of rawCatalog.stickers) {
    assert.equal(STICKER_CATALOG[s.name as StickerName].accent, s.accent);
  }
});
