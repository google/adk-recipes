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

import type { InvestigationsPage } from "../../lib/aqua-types";

/**
 * Chooses the page of the table to draw while the page asked for may still
 * load. The rows of the last page read stay, so the table does not blink
 * between pages. A page without rows never stays: it would read as "no
 * investigations" while the next page loads.
 *
 * @param page - The page asked for, or undefined while it loads.
 * @param kept - The page drawn before, when it belongs to the same agent,
 *   filter and day; undefined otherwise.
 * @returns The page to draw, or undefined when there is none to draw yet.
 */
export function resolveShownPage(
  page: InvestigationsPage | undefined,
  kept: InvestigationsPage | undefined,
): InvestigationsPage | undefined {
  if (page) return page;
  return kept && kept.investigations.length > 0 ? kept : undefined;
}

/**
 * Finds the page a reader lands on when the page asked for is past the end:
 * a page without rows after the last page the total names.
 *
 * @param page - The page asked for, or undefined while it loads.
 * @param current - Its number, from 1.
 * @param pageSize - The rows of a page.
 * @returns The last page that has rows, the first page when the server sent
 *   no total, and null for a page that stays.
 */
export function resolveLandingPage(
  page: InvestigationsPage | undefined,
  current: number,
  pageSize: number,
): number | null {
  if (!page) return null;
  if (current <= 1 || page.investigations.length > 0) return null;
  const total = page.total ?? 0;
  const last = total > 0 ? Math.ceil(total / pageSize) : 1;
  return last < current ? last : null;
}

/**
 * Tells whether the table block says that it loads. A page past the end is
 * still on its way to the page it lands on: "No investigations yet" in that
 * moment would be wrong.
 *
 * @param shownPage - The page to draw, or undefined.
 * @param landingPage - The page the reader is sent to, or null.
 * @returns True when the block shows its loading state.
 */
export function isTablePageLoading(
  shownPage: InvestigationsPage | undefined,
  landingPage: number | null,
): boolean {
  return shownPage === undefined || landingPage !== null;
}

/** Rows of a page the server allows at most. */
const WHOLE_LIST_PAGE_SIZE = 100;

/** Pages read for a list that the page filters itself: 2,000 investigations,
 *  more than a year at four a day. */
export const WHOLE_LIST_PAGES = 20;

/** Every investigation that matches the filters of the server, newest
 *  first. The page filters and pages this list itself, for the filters the
 *  server does not have. */
export interface WholeInvestigationList extends InvestigationsPage {
  readonly whole: true;
  /** True when the agent has more investigations than were read. */
  readonly truncated: boolean;
}

/**
 * Tells the list of every investigation from one page of the server.
 *
 * @param page - A page, a whole list, or undefined.
 * @returns True for a whole list.
 */
export function isWholeList(
  page: InvestigationsPage | undefined,
): page is WholeInvestigationList {
  return page !== undefined && "whole" in page;
}

/**
 * Reads every page of the investigation list, 100 rows at a time, up to
 * `WHOLE_LIST_PAGES` pages.
 *
 * @param readPage - Reads one page of the list, from 1, newest first.
 * @returns The rows of every page read, newest first, each once.
 */
export async function loadWholeInvestigationList(
  readPage: (page: number, pageSize: number) => Promise<InvestigationsPage>,
): Promise<WholeInvestigationList> {
  const investigations: InvestigationsPage["investigations"] = [];
  const seen = new Set<string>();
  let total: number | null = null;
  let read = 0;
  for (let page = 1; page <= WHOLE_LIST_PAGES; page++) {
    const answer = await readPage(page, WHOLE_LIST_PAGE_SIZE);
    total = answer.total;
    read += answer.investigations.length;
    // A list that grows between two requests repeats a row on the next page.
    for (const item of answer.investigations) {
      if (seen.has(item.investigation_id)) continue;
      seen.add(item.investigation_id);
      investigations.push(item);
    }
    // An agent that does not page its list answers with all of it at once.
    if (answer.investigations.length === 0 || total === null || read >= total) {
      break;
    }
  }
  return {
    investigations,
    total,
    next_page_token: null,
    whole: true,
    truncated: total !== null && read < total,
  };
}

/**
 * Finds the page a reader lands on when the page asked for is past the end
 * of a list the page filters itself.
 *
 * @param rows - The rows that match the filters.
 * @param current - The page asked for, from 1.
 * @param pageSize - The rows of a page.
 * @returns The last page that has rows, and null for a page that stays.
 */
export function resolveWholeListLandingPage(
  rows: number,
  current: number,
  pageSize: number,
): number | null {
  if (current <= 1 || (current - 1) * pageSize < rows) return null;
  return Math.max(1, Math.ceil(rows / pageSize));
}
