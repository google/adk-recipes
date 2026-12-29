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

import { describe, expect, it } from "vitest";
import type {
  InvestigationListItem,
  InvestigationsPage,
} from "../../lib/aqua-types";
import {
  isTablePageLoading,
  isWholeList,
  loadWholeInvestigationList,
  resolveLandingPage,
  resolveShownPage,
  resolveWholeListLandingPage,
  WHOLE_LIST_PAGES,
} from "./table-page";

function buildPage(
  rows: number,
  total: number | null = null,
): InvestigationsPage {
  return {
    investigations: Array.from(
      { length: rows },
      (_, index) =>
        ({ investigation_id: `inv-${index}` }) as InvestigationListItem,
    ),
    total,
    next_page_token: null,
  };
}

describe("The page of the investigations table", () => {
  // Page 9 of a table that has 60 rows: the server answers with no row.
  const pastTheEnd = buildPage(0, 60);

  it("sends a page past the end to the last page that has rows", () => {
    expect(resolveLandingPage(pastTheEnd, 9, 25)).toBe(3);
    // Without a total the first page is the only page known to exist.
    expect(resolveLandingPage(buildPage(0), 9, 25)).toBe(1);
    expect(resolveLandingPage(buildPage(0, 0), 2, 25)).toBe(1);
    // A page that stays: one with rows, the first page, the last page of a
    // table that got shorter by less than a page, and a page still loading.
    expect(resolveLandingPage(buildPage(10, 60), 3, 25)).toBeNull();
    expect(resolveLandingPage(buildPage(0, 0), 1, 25)).toBeNull();
    expect(resolveLandingPage(buildPage(0, 60), 3, 25)).toBeNull();
    expect(resolveLandingPage(undefined, 9, 25)).toBeNull();
  });

  it("says that it loads while a page past the end is on its way to the page it lands on", () => {
    // The empty page has arrived and the redirect has not happened yet:
    // the block must not say that there are no investigations.
    expect(isTablePageLoading(pastTheEnd, 3)).toBe(true);
    expect(isTablePageLoading(undefined, null)).toBe(true);
    // An empty table that stays is drawn as empty, and a page with rows as
    // rows.
    expect(isTablePageLoading(buildPage(0, 0), null)).toBe(false);
    expect(isTablePageLoading(buildPage(10, 60), null)).toBe(false);
  });

  it("keeps the rows of the last page while the next one loads, and never an empty page", () => {
    const rows = buildPage(25, 60);
    expect(resolveShownPage(undefined, rows)).toBe(rows);
    // The empty page past the end does not stay while the last page loads:
    // it would read as "no investigations".
    expect(resolveShownPage(undefined, pastTheEnd)).toBeUndefined();
    expect(resolveShownPage(undefined, undefined)).toBeUndefined();
    // The page asked for wins once it is there, also when it is empty.
    expect(resolveShownPage(pastTheEnd, rows)).toBe(pastTheEnd);
  });
});

describe("loadWholeInvestigationList", () => {
  const rows = (from: number, count: number) =>
    Array.from(
      { length: count },
      (_, index) =>
        ({ investigation_id: `inv-${from + index}` }) as InvestigationListItem,
    );

  it("reads pages of 100 until it has the total, and keeps a repeated row once", async () => {
    const calls: [number, number][] = [];
    const list = await loadWholeInvestigationList(async (page, pageSize) => {
      calls.push([page, pageSize]);
      // The list grew by one between the requests: the second page starts
      // with the last row of the first.
      const from = page === 1 ? 0 : 99;
      const count = page === 1 ? 100 : 31;
      return {
        investigations: rows(from, count),
        total: 131,
        next_page_token: null,
      };
    });
    expect(calls).toEqual([
      [1, 100],
      [2, 100],
    ]);
    expect(list.investigations.length).toBe(130);
    expect(list.truncated).toBe(false);
    expect(isWholeList(list)).toBe(true);
    expect(isWholeList(buildPage(3, 3))).toBe(false);
    expect(isWholeList(undefined)).toBe(false);
  });

  it("stops at an agent that does not page, at an empty page, and at its page limit", async () => {
    let calls = 0;
    const unpaged = await loadWholeInvestigationList(async () => {
      calls += 1;
      return { investigations: rows(0, 7), total: null, next_page_token: null };
    });
    expect(calls).toBe(1);
    expect(unpaged.truncated).toBe(false);

    calls = 0;
    await loadWholeInvestigationList(async (page) => {
      calls += 1;
      return {
        investigations: page === 1 ? rows(0, 100) : [],
        total: 500,
        next_page_token: null,
      };
    });
    expect(calls).toBe(2);

    calls = 0;
    const capped = await loadWholeInvestigationList(async (page) => {
      calls += 1;
      return {
        investigations: rows((page - 1) * 100, 100),
        total: 5000,
        next_page_token: null,
      };
    });
    expect(calls).toBe(WHOLE_LIST_PAGES);
    expect(capped.investigations.length).toBe(WHOLE_LIST_PAGES * 100);
    expect(capped.truncated).toBe(true);
  });
});

describe("resolveWholeListLandingPage", () => {
  it("stays on a page that has rows and lands on the last one past the end", () => {
    expect(resolveWholeListLandingPage(26, 1, 25)).toBeNull();
    expect(resolveWholeListLandingPage(26, 2, 25)).toBeNull();
    expect(resolveWholeListLandingPage(26, 3, 25)).toBe(2);
    expect(resolveWholeListLandingPage(25, 2, 25)).toBe(1);
    expect(resolveWholeListLandingPage(0, 4, 25)).toBe(1);
    expect(resolveWholeListLandingPage(0, 1, 25)).toBeNull();
  });
});
