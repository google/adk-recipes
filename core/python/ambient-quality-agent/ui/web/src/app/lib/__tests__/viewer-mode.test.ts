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

/**
 * The viewer switch and the storage it isolates.
 *
 * index.html's first script replaces the storage; each test runs it in a
 * JSDOM window of its own, as a page load would.
 */
import { readFileSync } from "node:fs";
import path from "node:path";
import { type DOMWindow, JSDOM } from "jsdom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { isViewerMode } from "../viewer-mode";

const META = '<meta name="aqua-viewer" content="1">';

const INDEX_HTML = readFileSync(
  path.resolve(__dirname, "../../../index.html"),
  "utf8",
);

/** Every `<script>` in src/index.html, in document order, with its offset. */
const SCRIPTS = [
  ...INDEX_HTML.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/g),
].map((match) => ({
  attributes: match[1] ?? "",
  body: match[2] ?? "",
  offset: match.index ?? -1,
}));

const STORAGE_SCRIPT = SCRIPTS[0]?.body ?? "";

/** Runs index.html's storage script over `window`, as the browser does
 *  while it parses the shell. */
function runStorageScript(win: unknown, doc: unknown): void {
  new Function("window", "document", STORAGE_SCRIPT)(win, doc);
}

/** A fresh window whose head holds `head`, after the storage script ran;
 *  `prepare` sees it before. */
function loadShell(
  head: string,
  prepare?: (win: DOMWindow) => void,
): DOMWindow {
  const dom = new JSDOM(`<!doctype html><html><head>${head}</head></html>`, {
    url: "https://aqua.example/",
  });
  const win = dom.window;
  prepare?.(win);
  runStorageScript(win, win.document);
  return win;
}

function addViewerMeta(content = "1"): HTMLMetaElement {
  const meta = document.createElement("meta");
  meta.name = "aqua-viewer";
  meta.content = content;
  document.head.prepend(meta);
  return meta;
}

describe("isViewerMode", () => {
  afterEach(() => {
    for (const meta of document.querySelectorAll('meta[name="aqua-viewer"]'))
      meta.remove();
  });

  it("is off without the meta tag", () => {
    expect(isViewerMode()).toBe(false);
  });

  it("is on with the meta tag", () => {
    addViewerMeta();
    expect(isViewerMode()).toBe(true);
  });

  it("is off when the tag says anything but 1", () => {
    addViewerMeta("0");
    expect(isViewerMode()).toBe(false);
  });
});

describe("src/index.html's storage script", () => {
  it("is a classic, import-free script before the theme script and sets Trusted Types meta", () => {
    const theme = SCRIPTS.findIndex((s) => s.body.includes("aqua.theme"));

    expect(SCRIPTS[0]?.attributes).not.toMatch(/\b(type|src)\s*=/);
    expect(STORAGE_SCRIPT).not.toMatch(/\bimport\b/);
    expect(STORAGE_SCRIPT).toContain('meta[name="aqua-viewer"][content="1"]');
    expect(SCRIPTS[0]?.offset).toBeGreaterThan(INDEX_HTML.indexOf("<head>"));
    expect(theme).toBeGreaterThan(0);
    expect(INDEX_HTML).toContain('<meta name="aqua-trusted-types" content="1"');
    expect(INDEX_HTML).not.toMatch(
      /https:\/\/fonts\.(?:googleapis|gstatic)\.com/,
    );
  });

  it("leaves the browser's storage alone without the meta tag", () => {
    const real: unknown[] = [];
    const win = loadShell("", (w) => {
      real.push(w.localStorage, w.sessionStorage);
    });

    expect([win.localStorage, win.sessionStorage]).toEqual(real);
    expect(win.localStorage).toBe(real[0]);
  });

  it("keeps everything stored in memory in viewer mode", () => {
    const real: Storage[] = [];
    const win = loadShell(META, (w) => {
      real.push(w.localStorage, w.sessionStorage);
    });
    const local = win.localStorage;

    local.setItem("aqua.theme", "light");
    win.sessionStorage.setItem("scroll", "120");
    local.setItem("aqua.rail", "[20,80]");
    local.removeItem("aqua.rail");

    expect(local.getItem("aqua.theme")).toBe("light");
    expect(win.sessionStorage.getItem("scroll")).toBe("120");
    expect(local).toHaveLength(1);
    expect(local.key(0)).toBe("aqua.theme");
    expect(local.key(1)).toBeNull();
    expect(real.map((storage) => storage.length)).toEqual([0, 0]);
    local.clear();
    expect(local).toHaveLength(0);
  });

  it("hides IndexedDB and the Cache API in viewer mode", () => {
    const win = loadShell(META, (w) => {
      for (const name of ["indexedDB", "caches"])
        Object.defineProperty(w, name, { value: {}, configurable: true });
    });

    expect(Reflect.get(win, "indexedDB")).toBeUndefined();
    expect(Reflect.get(win, "caches")).toBeUndefined();
  });

  it("stops the page when the storage cannot be replaced", () => {
    const stop = vi.fn();

    expect(() =>
      loadShell(META, (w) => {
        Object.defineProperty(w, "sessionStorage", {
          value: {},
          configurable: false,
        });
        Object.defineProperty(w, "stop", { value: stop, configurable: true });
      }),
    ).toThrow();
    expect(stop).toHaveBeenCalledOnce();
  });
});
