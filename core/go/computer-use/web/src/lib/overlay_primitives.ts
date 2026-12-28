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

// Pure declarative geometry and catalog definitions for screen overlay
// stickers, geometric/diagram shapes, and styled textfields.
// Zero raw HTML strings; every SVG element is typed data for Svelte templates.

import catalog from "../../../internal/overlays/catalog.json" with {
  type: "json",
};
import type { Annotation, TextFieldFontSize } from "./protocol";

export type StickerName =
  | "check"
  | "cross"
  | "star"
  | "heart"
  | "thumbs_up"
  | "thumbs_down"
  | "fire"
  | "sparkles"
  | "lightning"
  | "warning"
  | "info"
  | "question"
  | "bulb"
  | "pin"
  | "flag"
  | "trophy"
  | "target"
  | "rocket"
  | "clock"
  | "lock"
  | "eye"
  | "smile"
  | "party"
  | "medal";

export type ShapeName =
  | "rect"
  | "rounded_rect"
  | "ellipse"
  | "triangle"
  | "diamond"
  | "pentagon"
  | "hexagon"
  | "star"
  | "heart"
  | "cloud"
  | "pill"
  | "ring"
  | "plus"
  | "cross"
  | "check"
  | "bracket"
  | "line"
  | "double_arrow"
  | "underline"
  | "strikethrough";

export type TextFieldVariant =
  | "box"
  | "sticky"
  | "speech"
  | "thought"
  | "code"
  | "quote"
  | "badge"
  | "heading"
  | "field";

interface CatalogPathCmd {
  op: string;
  p: readonly number[];
}

interface CatalogShapeSpec {
  name: ShapeName;
  geometry: string;
  w: number;
  h: number;
  linearSpan: number;
  fillable: boolean;
  closed: boolean;
  doubleArrow: boolean;
  strokeWidth: number;
  radius: number;
  radiusRatio: number;
  radiusMax: number;
  sides: number;
  innerRatio: number;
  startAngleDeg: number;
  curveBulgeRatio: number;
  curveBulgeMax: number;
  subpaths: readonly (readonly CatalogPathCmd[])[];
}

export interface TextFieldSpec {
  name: TextFieldVariant;
  w: number;
  autoSize: boolean;
  defaultBg: string;
  renderBg: string;
}

export type StickerPart =
  | {
      tag: "path";
      d: string;
      fill?: string;
      stroke?: string;
      strokeWidth?: number;
      strokeLinecap?: "round" | "butt" | "square";
      strokeLinejoin?: "round" | "miter" | "bevel";
      opacity?: number;
    }
  | {
      tag: "circle";
      cx: number;
      cy: number;
      r: number;
      fill?: string;
      stroke?: string;
      strokeWidth?: number;
      opacity?: number;
    }
  | {
      tag: "rect";
      x: number;
      y: number;
      width: number;
      height: number;
      rx?: number;
      fill?: string;
      stroke?: string;
      strokeWidth?: number;
    }
  | {
      tag: "line";
      x1: number;
      y1: number;
      x2: number;
      y2: number;
      stroke: string;
      strokeWidth: number;
      strokeLinecap?: "round" | "butt" | "square";
    };

export interface StickerDef {
  name: StickerName;
  /** Backing silhouette rendered twice: thick white die-cut rim, then artwork on top. */
  backing: StickerPart[];
  parts: StickerPart[];
  accent: string;
}

export const CANONICAL_STICKERS: readonly StickerName[] = catalog.stickers.map(
  (s) => s.name as StickerName,
);

export const CANONICAL_SHAPES: readonly ShapeName[] = catalog.shapes.map(
  (s) => s.name as ShapeName,
);

export const CANONICAL_TEXTFIELD_VARIANTS: readonly TextFieldVariant[] =
  catalog.textFields.map((v) => v.name as TextFieldVariant);

export const STICKER_DEFAULT_SIZE = catalog.defaults.sticker.w;

const STICKER_SET = new Set<string>(CANONICAL_STICKERS);
const SHAPE_SPEC_MAP = new Map<ShapeName, CatalogShapeSpec>(
  catalog.shapes.map((raw) => {
    const spec: CatalogShapeSpec = {
      ...catalog.defaults.shape,
      fillable: false,
      closed: false,
      doubleArrow: false,
      radius: 0,
      radiusRatio: 0,
      radiusMax: 0,
      sides: 0,
      innerRatio: 0,
      startAngleDeg: 0,
      curveBulgeRatio: 0,
      curveBulgeMax: 0,
      subpaths: [],
      ...(raw as Partial<CatalogShapeSpec>),
      name: raw.name as ShapeName,
      geometry: raw.geometry,
    };
    return [spec.name, spec];
  }),
);
const TEXTFIELD_SPEC_MAP = new Map<TextFieldVariant, TextFieldSpec>(
  catalog.textFields.map((raw) => {
    const v = raw as Partial<TextFieldSpec> & { name: string };
    const autoSize = Boolean(v.autoSize);
    const spec: TextFieldSpec = {
      ...catalog.defaults.textfield,
      defaultBg: "",
      ...v,
      name: v.name as TextFieldVariant,
      autoSize,
      w: autoSize ? 0 : (v.w ?? catalog.defaults.textfield.w),
    };
    return [spec.name, spec];
  }),
);
const FONT_SIZE_SET = new Set<string>(catalog.fontSizes);

const RE_CSS_HEX =
  /^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$/;
const RE_CSS_FUNC = /^(?:rgb|rgba|hsl|hsla)\(\s*[0-9.+%\s,/]+\)$/;
const RE_CSS_NAMED = /^[a-zA-Z]{3,20}$/;

/** Validates a CSS color token to prevent style-declaration injection. */
export function sanitizeCssColor(
  raw: string | undefined,
  allowNone = false,
): string {
  const s = (raw ?? "").trim();
  if (!s || s.length > 64) return "";
  const lower = s.toLowerCase();
  if (allowNone && (lower === "none" || lower === "transparent")) return lower;
  if (RE_CSS_HEX.test(s)) return s;
  if (RE_CSS_FUNC.test(lower)) return s;
  if (RE_CSS_NAMED.test(s) && lower !== "none") return lower;
  return "";
}

function normToken(raw: string | undefined): string {
  return (raw ?? "")
    .trim()
    .toLowerCase()
    .replace(/[\s_-]+/g, "_")
    .replace(/^_|_$/g, "");
}

export function resolveStickerName(raw: string | undefined): StickerName {
  const tok = normToken(raw);
  return STICKER_SET.has(tok)
    ? (tok as StickerName)
    : (catalog.defaults.sticker.name as StickerName);
}

export function resolveShapeName(raw: string | undefined): ShapeName {
  const tok = normToken(raw);
  return SHAPE_SPEC_MAP.has(tok as ShapeName)
    ? (tok as ShapeName)
    : (catalog.defaults.shape.name as ShapeName);
}

export function resolveTextFieldVariant(
  raw: string | undefined,
): TextFieldVariant {
  const tok = normToken(raw);
  return TEXTFIELD_SPEC_MAP.has(tok as TextFieldVariant)
    ? (tok as TextFieldVariant)
    : (catalog.defaults.textfield.name as TextFieldVariant);
}

export function getTextFieldSpec(raw: string | undefined): TextFieldSpec {
  const variant = resolveTextFieldVariant(raw);
  const spec = TEXTFIELD_SPEC_MAP.get(variant);
  if (!spec) {
    throw new Error(`Unknown text field variant: ${variant}`);
  }
  return spec;
}

export function resolveFontSizeToken(
  raw: string | undefined,
): TextFieldFontSize {
  const tok = normToken(raw);
  return FONT_SIZE_SET.has(tok)
    ? (tok as TextFieldFontSize)
    : (catalog.defaults.textfield.fontSize as TextFieldFontSize);
}

export function isLinearShape(shape: ShapeName): boolean {
  return SHAPE_SPEC_MAP.get(shape)?.geometry === "linear";
}

// 24 crisp 64x64 die-cut stickers (white backing silhouette + vivid vector foreground).
const STICKER_ART: Record<
  StickerName,
  { backing: StickerPart[]; parts: StickerPart[] }
> = {
  check: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#10b981" },
      {
        tag: "circle",
        cx: 32,
        cy: 32,
        r: 20,
        fill: "none",
        stroke: "#34d399",
        strokeWidth: 2,
        opacity: 0.65,
      },
      {
        tag: "path",
        d: "M20 33 L28 41 L45 23",
        fill: "none",
        stroke: "#ffffff",
        strokeWidth: 5.5,
        strokeLinecap: "round",
        strokeLinejoin: "round",
      },
    ],
  },
  cross: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#ef4444" },
      {
        tag: "circle",
        cx: 32,
        cy: 32,
        r: 20,
        fill: "none",
        stroke: "#fca5a5",
        strokeWidth: 2,
        opacity: 0.55,
      },
      {
        tag: "line",
        x1: 22,
        y1: 22,
        x2: 42,
        y2: 42,
        stroke: "#ffffff",
        strokeWidth: 5.5,
        strokeLinecap: "round",
      },
      {
        tag: "line",
        x1: 42,
        y1: 22,
        x2: 22,
        y2: 42,
        stroke: "#ffffff",
        strokeWidth: 5.5,
        strokeLinecap: "round",
      },
    ],
  },
  star: {
    backing: [
      {
        tag: "path",
        d: "M32 7 L39.2 21.8 L55.5 24.1 L43.7 35.6 L46.5 51.8 L32 44.1 L17.5 51.8 L20.3 35.6 L8.5 24.1 L24.8 21.8 Z",
      },
    ],
    parts: [
      {
        tag: "path",
        d: "M32 7 L39.2 21.8 L55.5 24.1 L43.7 35.6 L46.5 51.8 L32 44.1 L17.5 51.8 L20.3 35.6 L8.5 24.1 L24.8 21.8 Z",
        fill: "#fbbf24",
        stroke: "#d97706",
        strokeWidth: 2.2,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M32 13 L36.5 23 L47.5 24.6 L39.5 32.2",
        fill: "none",
        stroke: "#fef3c7",
        strokeWidth: 2.4,
        strokeLinecap: "round",
        strokeLinejoin: "round",
        opacity: 0.85,
      },
    ],
  },
  heart: {
    backing: [
      {
        tag: "path",
        d: "M32 54 C32 54 10 40.5 10 24.5 C10 16.8 16 11 23 11 C27.4 11 30.6 13.4 32 16.5 C33.4 13.4 36.6 11 41 11 C48 11 54 16.8 54 24.5 C54 40.5 32 54 32 54 Z",
      },
    ],
    parts: [
      {
        tag: "path",
        d: "M32 54 C32 54 10 40.5 10 24.5 C10 16.8 16 11 23 11 C27.4 11 30.6 13.4 32 16.5 C33.4 13.4 36.6 11 41 11 C48 11 54 16.8 54 24.5 C54 40.5 32 54 32 54 Z",
        fill: "#f43f5e",
        stroke: "#be123c",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M17.5 23 C17.5 19.2 20.2 16.5 23.8 16.5",
        fill: "none",
        stroke: "#ffe4e6",
        strokeWidth: 3,
        strokeLinecap: "round",
        opacity: 0.85,
      },
    ],
  },
  thumbs_up: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#3b82f6" },
      {
        tag: "rect",
        x: 16,
        y: 29,
        width: 7,
        height: 16,
        rx: 2.5,
        fill: "#dbeafe",
      },
      {
        tag: "path",
        d: "M25 30 L31.2 18.5 C32.2 16.7 35 17.3 35 19.6 L34.4 27.5 H44.2 C46.8 27.5 48.6 29.8 48 32.3 L45.5 42.3 C45 44 43.5 45 41.7 45 H27 C25.9 45 25 44.1 25 43 Z",
        fill: "#ffffff",
      },
    ],
  },
  thumbs_down: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#f43f5e" },
      {
        tag: "rect",
        x: 41,
        y: 19,
        width: 7,
        height: 16,
        rx: 2.5,
        fill: "#ffe4e6",
      },
      {
        tag: "path",
        d: "M39 34 L32.8 45.5 C31.8 47.3 29 46.7 29 44.4 L29.6 36.5 H19.8 C17.2 36.5 15.4 34.2 16 31.7 L18.5 21.7 C19 20 20.5 19 22.3 19 H37 C38.1 19 39 19.9 39 21 Z",
        fill: "#ffffff",
      },
    ],
  },
  fire: {
    backing: [
      {
        tag: "path",
        d: "M34 8 C35 18 24 22 24 31 C24 27 20 24 18 22 C13 28 13 39 19 46 C23 51 28 54 33 54 C44 54 51 45 50 33 C49 23 42 14 34 8 Z",
      },
    ],
    parts: [
      {
        tag: "path",
        d: "M34 8 C35 18 24 22 24 31 C24 27 20 24 18 22 C13 28 13 39 19 46 C23 51 28 54 33 54 C44 54 51 45 50 33 C49 23 42 14 34 8 Z",
        fill: "#f97316",
        stroke: "#c2410c",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M33 26 C35 32 28 36 28 42 C28 46.5 31 50 35 50 C40 50 43 45.5 42.5 40 C42 34 37.5 29.5 33 26 Z",
        fill: "#fde047",
      },
    ],
  },
  sparkles: {
    backing: [
      {
        tag: "path",
        d: "M27 10 L31.5 23.5 L45 28 L31.5 32.5 L27 46 L22.5 32.5 L9 28 L22.5 23.5 Z",
      },
      {
        tag: "path",
        d: "M48 11 L50.2 17.8 L57 20 L50.2 22.2 L48 29 L45.8 22.2 L39 20 L45.8 17.8 Z",
      },
      {
        tag: "path",
        d: "M45 36 L47 42 L53 44 L47 46 L45 52 L43 46 L37 44 L43 42 Z",
      },
    ],
    parts: [
      {
        tag: "path",
        d: "M27 10 L31.5 23.5 L45 28 L31.5 32.5 L27 46 L22.5 32.5 L9 28 L22.5 23.5 Z",
        fill: "#8b5cf6",
        stroke: "#6d28d9",
        strokeWidth: 1.8,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M48 11 L50.2 17.8 L57 20 L50.2 22.2 L48 29 L45.8 22.2 L39 20 L45.8 17.8 Z",
        fill: "#fbbf24",
        stroke: "#d97706",
        strokeWidth: 1.4,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M45 36 L47 42 L53 44 L47 46 L45 52 L43 46 L37 44 L43 42 Z",
        fill: "#38bdf8",
        stroke: "#0284c7",
        strokeWidth: 1.4,
        strokeLinejoin: "round",
      },
    ],
  },
  lightning: {
    backing: [{ tag: "path", d: "M36 7 L15 35 H30 L26 57 L49 28 H34 Z" }],
    parts: [
      {
        tag: "path",
        d: "M36 7 L15 35 H30 L26 57 L49 28 H34 Z",
        fill: "#facc15",
        stroke: "#ca8a04",
        strokeWidth: 2.2,
        strokeLinejoin: "round",
      },
      {
        tag: "path",
        d: "M34 15 L22 31",
        fill: "none",
        stroke: "#fef9c3",
        strokeWidth: 2.4,
        strokeLinecap: "round",
      },
    ],
  },
  warning: {
    backing: [{ tag: "path", d: "M32 9 L55 51 H9 Z" }],
    parts: [
      {
        tag: "path",
        d: "M32 9 L55 51 H9 Z",
        fill: "#f59e0b",
        stroke: "#b45309",
        strokeWidth: 2.4,
        strokeLinejoin: "round",
      },
      {
        tag: "line",
        x1: 32,
        y1: 23,
        x2: 32,
        y2: 37,
        stroke: "#1e293b",
        strokeWidth: 4.5,
        strokeLinecap: "round",
      },
      { tag: "circle", cx: 32, cy: 44, r: 2.8, fill: "#1e293b" },
    ],
  },
  info: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#0ea5e9" },
      { tag: "circle", cx: 32, cy: 21, r: 3.2, fill: "#ffffff" },
      {
        tag: "line",
        x1: 32,
        y1: 29,
        x2: 32,
        y2: 45,
        stroke: "#ffffff",
        strokeWidth: 5.2,
        strokeLinecap: "round",
      },
    ],
  },
  question: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 24 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 24, fill: "#6366f1" },
      {
        tag: "path",
        d: "M24.5 25 C24.5 20.3 27.8 17.5 32.4 17.5 C36.8 17.5 39.8 20.1 39.8 23.9 C39.8 27.4 37.4 29.1 34.4 31 C32.7 32.1 32 33.4 32 35.8",
        fill: "none",
        stroke: "#ffffff",
        strokeWidth: 4.8,
        strokeLinecap: "round",
      },
      { tag: "circle", cx: 32, cy: 44, r: 3.1, fill: "#ffffff" },
    ],
  },
  bulb: {
    backing: [
      {
        tag: "path",
        d: "M32 10 C21.5 10 14 17.6 14 27 C14 33.2 17.5 38.4 22.5 41.5 V47 H41.5 V41.5 C46.5 38.4 50 33.2 50 27 C50 17.6 42.5 10 32 10 Z",
      },
      { tag: "rect", x: 24, y: 47, width: 16, height: 8, rx: 3 },
    ],
    parts: [
      {
        tag: "path",
        d: "M32 10 C21.5 10 14 17.6 14 27 C14 33.2 17.5 38.4 22.5 41.5 V46.5 H41.5 V41.5 C46.5 38.4 50 33.2 50 27 C50 17.6 42.5 10 32 10 Z",
        fill: "#fde047",
        stroke: "#ca8a04",
        strokeWidth: 2,
      },
      {
        tag: "rect",
        x: 24,
        y: 46,
        width: 16,
        height: 8.5,
        rx: 3,
        fill: "#475569",
      },
      {
        tag: "line",
        x1: 26,
        y1: 50,
        x2: 38,
        y2: 50,
        stroke: "#94a3b8",
        strokeWidth: 2,
        strokeLinecap: "round",
      },
      {
        tag: "path",
        d: "M24 25 C24 20.5 27.2 17.5 31 17.5",
        fill: "none",
        stroke: "#ffffff",
        strokeWidth: 3,
        strokeLinecap: "round",
        opacity: 0.9,
      },
    ],
  },
  pin: {
    backing: [
      { tag: "path", d: "M38 10 L54 26 L44 33 L42 41 L30 29 L38 27 Z" },
      {
        tag: "line",
        x1: 31,
        y1: 33,
        x2: 14,
        y2: 50,
        stroke: "#ffffff",
        strokeWidth: 5,
        strokeLinecap: "round",
      },
    ],
    parts: [
      {
        tag: "line",
        x1: 31,
        y1: 33,
        x2: 14,
        y2: 50,
        stroke: "#64748b",
        strokeWidth: 4,
        strokeLinecap: "round",
      },
      {
        tag: "path",
        d: "M37 11 L53 27 L46 31 L42 42 L22 22 L33 18 Z",
        fill: "#ef4444",
        stroke: "#b91c1c",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      {
        tag: "line",
        x1: 37,
        y1: 16,
        x2: 47,
        y2: 26,
        stroke: "#fecaca",
        strokeWidth: 2.5,
        strokeLinecap: "round",
      },
    ],
  },
  flag: {
    backing: [{ tag: "path", d: "M16 11 H51 L43 24 L51 37 H16 V54" }],
    parts: [
      {
        tag: "line",
        x1: 16,
        y1: 10,
        x2: 16,
        y2: 54,
        stroke: "#475569",
        strokeWidth: 4.5,
        strokeLinecap: "round",
      },
      {
        tag: "path",
        d: "M18 12 H50 L43 24.5 L50 37 H18 Z",
        fill: "#f97316",
        stroke: "#c2410c",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      { tag: "circle", cx: 16, cy: 10, r: 3.2, fill: "#94a3b8" },
    ],
  },
  trophy: {
    backing: [
      {
        tag: "path",
        d: "M19 12 H45 V28 C45 36 39 41 32 41 C25 41 19 36 19 28 Z",
      },
      { tag: "rect", x: 22, y: 46, width: 20, height: 7, rx: 2 },
    ],
    parts: [
      {
        tag: "path",
        d: "M19 17 H12 C12 25 15 30 20 31 M45 17 H52 C52 25 49 30 44 31",
        fill: "none",
        stroke: "#d97706",
        strokeWidth: 3.5,
        strokeLinecap: "round",
      },
      {
        tag: "path",
        d: "M19 12 H45 V28 C45 36 39 41 32 41 C25 41 19 36 19 28 Z",
        fill: "#fbbf24",
        stroke: "#d97706",
        strokeWidth: 2,
      },
      { tag: "rect", x: 29, y: 40, width: 6, height: 7, fill: "#d97706" },
      {
        tag: "rect",
        x: 21,
        y: 46,
        width: 22,
        height: 7,
        rx: 2.5,
        fill: "#475569",
      },
      {
        tag: "line",
        x1: 25,
        y1: 18,
        x2: 25,
        y2: 29,
        stroke: "#fef3c7",
        strokeWidth: 2.6,
        strokeLinecap: "round",
      },
    ],
  },
  target: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 23 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 23, fill: "#ef4444" },
      { tag: "circle", cx: 32, cy: 32, r: 16, fill: "#ffffff" },
      { tag: "circle", cx: 32, cy: 32, r: 10, fill: "#ef4444" },
      { tag: "circle", cx: 32, cy: 32, r: 4.5, fill: "#ffffff" },
      {
        tag: "line",
        x1: 52,
        y1: 12,
        x2: 35,
        y2: 29,
        stroke: "#1e293b",
        strokeWidth: 3.2,
        strokeLinecap: "round",
      },
      { tag: "path", d: "M32 32 L38 30 L34 26 Z", fill: "#1e293b" },
    ],
  },
  rocket: {
    backing: [
      {
        tag: "path",
        d: "M48 14 C36 14 25 22 20 34 L30 44 C42 39 50 28 50 16 Z",
      },
      { tag: "path", d: "M20 34 L12 36 L19 43 Z" },
      { tag: "path", d: "M30 44 L28 52 L21 45 Z" },
    ],
    parts: [
      { tag: "path", d: "M18 46 L11 53 L21 49 Z", fill: "#f97316" },
      { tag: "path", d: "M21 33 L12 36 L19 42 Z", fill: "#f43f5e" },
      { tag: "path", d: "M31 43 L28 52 L22 45 Z", fill: "#f43f5e" },
      {
        tag: "path",
        d: "M49 15 C37 15 26 23 20 34 L30 44 C41 38 49 27 49 15 Z",
        fill: "#6366f1",
        stroke: "#4338ca",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      {
        tag: "circle",
        cx: 37,
        cy: 27,
        r: 5,
        fill: "#38bdf8",
        stroke: "#ffffff",
        strokeWidth: 2,
      },
    ],
  },
  clock: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 23 }],
    parts: [
      { tag: "circle", cx: 32, cy: 32, r: 23, fill: "#0ea5e9" },
      { tag: "circle", cx: 32, cy: 32, r: 18.5, fill: "#ffffff" },
      {
        tag: "line",
        x1: 32,
        y1: 32,
        x2: 32,
        y2: 20,
        stroke: "#1e293b",
        strokeWidth: 3.4,
        strokeLinecap: "round",
      },
      {
        tag: "line",
        x1: 32,
        y1: 32,
        x2: 41,
        y2: 36,
        stroke: "#0ea5e9",
        strokeWidth: 3.4,
        strokeLinecap: "round",
      },
      { tag: "circle", cx: 32, cy: 32, r: 2.8, fill: "#1e293b" },
    ],
  },
  lock: {
    backing: [
      {
        tag: "path",
        d: "M22 28 V21 C22 15.5 26.5 11 32 11 C37.5 11 42 15.5 42 21 V28",
      },
      { tag: "rect", x: 15, y: 27, width: 34, height: 26, rx: 6 },
    ],
    parts: [
      {
        tag: "path",
        d: "M22 28 V21 C22 15.5 26.5 11 32 11 C37.5 11 42 15.5 42 21 V28",
        fill: "none",
        stroke: "#64748b",
        strokeWidth: 5,
        strokeLinecap: "round",
      },
      {
        tag: "rect",
        x: 15,
        y: 27,
        width: 34,
        height: 26,
        rx: 6,
        fill: "#f59e0b",
        stroke: "#b45309",
        strokeWidth: 2,
      },
      { tag: "circle", cx: 32, cy: 38, r: 3.5, fill: "#1e293b" },
      {
        tag: "line",
        x1: 32,
        y1: 40,
        x2: 32,
        y2: 46,
        stroke: "#1e293b",
        strokeWidth: 3.2,
        strokeLinecap: "round",
      },
    ],
  },
  eye: {
    backing: [
      {
        tag: "path",
        d: "M8 32 C14 20 22.5 15 32 15 C41.5 15 50 20 56 32 C50 44 41.5 49 32 49 C22.5 49 14 44 8 32 Z",
      },
    ],
    parts: [
      {
        tag: "path",
        d: "M8 32 C14 20 22.5 15 32 15 C41.5 15 50 20 56 32 C50 44 41.5 49 32 49 C22.5 49 14 44 8 32 Z",
        fill: "#ffffff",
        stroke: "#0891b2",
        strokeWidth: 3.5,
        strokeLinejoin: "round",
      },
      { tag: "circle", cx: 32, cy: 32, r: 10, fill: "#06b6d4" },
      { tag: "circle", cx: 32, cy: 32, r: 5, fill: "#0f172a" },
      { tag: "circle", cx: 35, cy: 29, r: 2.2, fill: "#ffffff" },
    ],
  },
  smile: {
    backing: [{ tag: "circle", cx: 32, cy: 32, r: 23 }],
    parts: [
      {
        tag: "circle",
        cx: 32,
        cy: 32,
        r: 23,
        fill: "#facc15",
        stroke: "#ca8a04",
        strokeWidth: 2,
      },
      { tag: "circle", cx: 24, cy: 27, r: 3, fill: "#1e293b" },
      { tag: "circle", cx: 40, cy: 27, r: 3, fill: "#1e293b" },
      {
        tag: "path",
        d: "M21 37 C23.8 43 28 45.5 32 45.5 C36 45.5 40.2 43 43 37",
        fill: "none",
        stroke: "#1e293b",
        strokeWidth: 3.6,
        strokeLinecap: "round",
      },
    ],
  },
  party: {
    backing: [
      { tag: "path", d: "M12 52 L24 22 L42 40 Z" },
      { tag: "circle", cx: 44, cy: 17, r: 4 },
      { tag: "circle", cx: 52, cy: 29, r: 3.5 },
    ],
    parts: [
      {
        tag: "path",
        d: "M12 52 L24 22 L42 40 Z",
        fill: "#fbbf24",
        stroke: "#d97706",
        strokeWidth: 2,
        strokeLinejoin: "round",
      },
      {
        tag: "line",
        x1: 20,
        y1: 32,
        x2: 32,
        y2: 44,
        stroke: "#8b5cf6",
        strokeWidth: 3.5,
      },
      {
        tag: "path",
        d: "M32 24 C36 18 40 16 45 14",
        fill: "none",
        stroke: "#f43f5e",
        strokeWidth: 3,
        strokeLinecap: "round",
      },
      {
        tag: "path",
        d: "M40 31 C45 29 49 30 53 28",
        fill: "none",
        stroke: "#38bdf8",
        strokeWidth: 3,
        strokeLinecap: "round",
      },
      { tag: "circle", cx: 34, cy: 13, r: 3.2, fill: "#10b981" },
      { tag: "circle", cx: 51, cy: 19, r: 3.2, fill: "#8b5cf6" },
      { tag: "circle", cx: 49, cy: 38, r: 2.8, fill: "#f97316" },
    ],
  },
  medal: {
    backing: [
      { tag: "path", d: "M19 10 H45 L38 30 H26 Z" },
      { tag: "circle", cx: 32, cy: 40, r: 15 },
    ],
    parts: [
      { tag: "path", d: "M19 10 H31 L34 29 H25 Z", fill: "#ef4444" },
      { tag: "path", d: "M45 10 H33 L30 29 H39 Z", fill: "#3b82f6" },
      {
        tag: "circle",
        cx: 32,
        cy: 40,
        r: 15,
        fill: "#fbbf24",
        stroke: "#d97706",
        strokeWidth: 2.2,
      },
      {
        tag: "path",
        d: "M32 31.5 L34.6 36.8 L40.5 37.6 L36.2 41.7 L37.2 47.5 L32 44.7 L26.8 47.5 L27.8 41.7 L23.5 37.6 L29.4 36.8 Z",
        fill: "#fef3c7",
      },
    ],
  },
};

export const STICKER_CATALOG = Object.fromEntries(
  catalog.stickers.map((s) => {
    const name = s.name as StickerName;
    return [name, { name, accent: s.accent, ...STICKER_ART[name] }];
  }),
) as Record<StickerName, StickerDef>;

function fmt(n: number): string {
  return n.toFixed(1);
}

function regularPolygonPath(
  cx: number,
  cy: number,
  rx: number,
  ry: number,
  sides: number,
  startAngleRad: number,
): string {
  const pts: string[] = [];
  for (let i = 0; i < sides; i++) {
    const a = startAngleRad + (Math.PI * 2 * i) / sides;
    const px = cx + rx * Math.cos(a);
    const py = cy + ry * Math.sin(a);
    pts.push(`${i === 0 ? "M" : "L"} ${fmt(px)} ${fmt(py)}`);
  }
  pts.push("Z");
  return pts.join(" ");
}

function starPath(
  cx: number,
  cy: number,
  rx: number,
  ry: number,
  points: number,
  innerRatio: number,
  startAngleRad: number,
): string {
  const pts: string[] = [];
  const total = points * 2;
  for (let i = 0; i < total; i++) {
    const a = startAngleRad + (Math.PI * i) / points;
    const scale = i % 2 === 0 ? 1 : innerRatio;
    const px = cx + rx * scale * Math.cos(a);
    const py = cy + ry * scale * Math.sin(a);
    pts.push(`${i === 0 ? "M" : "L"} ${fmt(px)} ${fmt(py)}`);
  }
  pts.push("Z");
  return pts.join(" ");
}

export function roundedRectPath(
  x: number,
  y: number,
  w: number,
  h: number,
  r: number,
): string {
  const rr = Math.min(r, w / 2, h / 2);
  return [
    `M ${fmt(x + rr)} ${fmt(y)}`,
    `H ${fmt(x + w - rr)}`,
    `Q ${fmt(x + w)} ${fmt(y)} ${fmt(x + w)} ${fmt(y + rr)}`,
    `V ${fmt(y + h - rr)}`,
    `Q ${fmt(x + w)} ${fmt(y + h)} ${fmt(x + w - rr)} ${fmt(y + h)}`,
    `H ${fmt(x + rr)}`,
    `Q ${fmt(x)} ${fmt(y + h)} ${fmt(x)} ${fmt(y + h - rr)}`,
    `V ${fmt(y + rr)}`,
    `Q ${fmt(x)} ${fmt(y)} ${fmt(x + rr)} ${fmt(y)}`,
    "Z",
  ].join(" ");
}

function ellipsePath(cx: number, cy: number, rx: number, ry: number): string {
  return `M ${fmt(cx - rx)} ${fmt(cy)} A ${fmt(rx)} ${fmt(ry)} 0 1 0 ${fmt(cx + rx)} ${fmt(cy)} A ${fmt(rx)} ${fmt(ry)} 0 1 0 ${fmt(cx - rx)} ${fmt(cy)} Z`;
}

function evalNormalizedSubpath(
  cmds: readonly CatalogPathCmd[],
  x: number,
  y: number,
  w: number,
  h: number,
  closed: boolean,
): string {
  const parts: string[] = [];
  for (const cmd of cmds) {
    const p = cmd.p;
    if (cmd.op === "M" || cmd.op === "L") {
      parts.push(`${cmd.op} ${fmt(x + w * p[0])} ${fmt(y + h * p[1])}`);
    } else if (cmd.op === "C") {
      parts.push(
        `C ${fmt(x + w * p[0])} ${fmt(y + h * p[1])}, ${fmt(x + w * p[2])} ${fmt(y + h * p[3])}, ${fmt(x + w * p[4])} ${fmt(y + h * p[5])}`,
      );
    }
  }
  if (closed) parts.push("Z");
  return parts.join(" ");
}

function arrowHeadPath(
  fromX: number,
  fromY: number,
  tipX: number,
  tipY: number,
): string {
  const dx = tipX - fromX;
  const dy = tipY - fromY;
  const len = Math.hypot(dx, dy) || 1;
  const ux = dx / len;
  const uy = dy / len;
  const headLen = 14;
  const headW = 6.5;
  const bx = tipX - ux * headLen;
  const by = tipY - uy * headLen;
  const nx = tipX - ux * headLen * 0.62;
  const ny = tipY - uy * headLen * 0.62;
  const px = -uy * headW;
  const py = ux * headW;
  return `M ${fmt(tipX)} ${fmt(tipY)} L ${fmt(bx + px)} ${fmt(by + py)} L ${fmt(nx)} ${fmt(ny)} L ${fmt(bx - px)} ${fmt(by - py)} Z`;
}

export interface ShapeGeometry {
  shape: ShapeName;
  isLinear: boolean;
  fillable: boolean;
  paths: string[];
  arrowHeads: string[];
  bounds: { x: number; y: number; w: number; h: number };
  cx: number;
  cy: number;
  strokeWidth: number;
}

/** Computes pixel-space SVG paths and bounds for any of the 20 built-in shapes. */
export function buildShapeGeometry(
  ann: Annotation,
  sx: (n: number) => number,
  sy: (n: number) => number,
): ShapeGeometry {
  const shape = resolveShapeName(ann.shape);
  const spec = SHAPE_SPEC_MAP.get(shape);
  if (!spec) {
    throw new Error(`Unknown shape: ${shape}`);
  }
  if (spec.geometry === "linear") {
    const x1 = sx(ann.x);
    const y1 = sy(ann.y);
    const span = Math.max(32, sx(ann.w && ann.w > 0 ? ann.w : spec.linearSpan));
    const x2 = ann.x2 != null ? sx(ann.x2) : x1 + span;
    const y2 = ann.y2 != null ? sy(ann.y2) : y1;
    const dx = x2 - x1;
    const dy = y2 - y1;
    const len = Math.hypot(dx, dy) || 1;
    const ux = dx / len;
    const uy = dy / len;

    let paths: string[];
    const arrowHeads: string[] = [];
    if (spec.doubleArrow) {
      const inset = Math.min(8, len * 0.2);
      paths = [
        `M ${fmt(x1 + ux * inset)} ${fmt(y1 + uy * inset)} L ${fmt(x2 - ux * inset)} ${fmt(y2 - uy * inset)}`,
      ];
      arrowHeads.push(
        arrowHeadPath(x1, y1, x2, y2),
        arrowHeadPath(x2, y2, x1, y1),
      );
    } else if (spec.curveBulgeRatio > 0) {
      const mx = (x1 + x2) / 2;
      const my =
        (y1 + y2) / 2 +
        Math.min(spec.curveBulgeMax, len * spec.curveBulgeRatio);
      paths = [
        `M ${fmt(x1)} ${fmt(y1)} Q ${fmt(mx)} ${fmt(my)} ${fmt(x2)} ${fmt(y2)}`,
      ];
    } else {
      paths = [`M ${fmt(x1)} ${fmt(y1)} L ${fmt(x2)} ${fmt(y2)}`];
    }

    const minX = Math.min(x1, x2);
    const minY = Math.min(y1, y2);
    return {
      shape,
      isLinear: true,
      fillable: false,
      paths,
      arrowHeads,
      bounds: {
        x: minX,
        y: minY - 10,
        w: Math.max(32, Math.abs(x2 - x1)),
        h: Math.max(24, Math.abs(y2 - y1)) + 20,
      },
      cx: (x1 + x2) / 2,
      cy: (y1 + y2) / 2,
      strokeWidth: spec.strokeWidth,
    };
  }

  const x = sx(ann.x);
  const y = sy(ann.y);
  const w = Math.max(28, sx(ann.w && ann.w > 0 ? ann.w : spec.w));
  const h = Math.max(28, sy(ann.h && ann.h > 0 ? ann.h : spec.h));
  const cx = x + w / 2;
  const cy = y + h / 2;
  const rx = w / 2;
  const ry = h / 2;

  let paths: string[] = [];
  switch (spec.geometry) {
    case "rounded_rect": {
      let r = spec.radius;
      if (r <= 0 && spec.radiusRatio > 0) {
        r = Math.min(w, h) * spec.radiusRatio;
        if (spec.radiusMax > 0 && r > spec.radiusMax) r = spec.radiusMax;
      }
      paths = [roundedRectPath(x, y, w, h, r)];
      break;
    }
    case "ellipse":
      paths = [ellipsePath(cx, cy, rx, ry)];
      break;
    case "ring":
      paths = [
        ellipsePath(cx, cy, rx, ry),
        ellipsePath(cx, cy, rx * spec.innerRatio, ry * spec.innerRatio),
      ];
      break;
    case "polygon":
      paths = [
        regularPolygonPath(
          cx,
          cy,
          rx,
          ry,
          spec.sides,
          (spec.startAngleDeg * Math.PI) / 180,
        ),
      ];
      break;
    case "star":
      paths = [
        starPath(
          cx,
          cy,
          rx,
          ry,
          spec.sides,
          spec.innerRatio,
          (spec.startAngleDeg * Math.PI) / 180,
        ),
      ];
      break;
    case "path":
      paths = spec.subpaths.map((sp) =>
        evalNormalizedSubpath(sp, x, y, w, h, spec.closed),
      );
      break;
  }

  return {
    shape,
    isLinear: false,
    fillable: spec.fillable,
    paths,
    arrowHeads: [],
    bounds: { x, y, w, h },
    cx,
    cy,
    strokeWidth: spec.strokeWidth,
  };
}

export function shapeFillStyle(
  ann: Annotation,
  color: string,
  fillable: boolean,
): {
  fill: string;
  fillOpacity: string;
} {
  if (!fillable) return { fill: "none", fillOpacity: "0" };
  const safeFill = sanitizeCssColor(ann.fill, true);
  if (safeFill === "none" || safeFill === "transparent") {
    return { fill: "none", fillOpacity: "0" };
  }
  if (safeFill) {
    return { fill: safeFill, fillOpacity: "0.88" };
  }
  return { fill: sanitizeCssColor(color) || "#3b82f6", fillOpacity: "0.14" };
}

export function clampRotation(rot: number | undefined): number {
  if (typeof rot !== "number" || !Number.isFinite(rot)) return 0;
  return Math.max(-180, Math.min(180, rot));
}
