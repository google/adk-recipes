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
import { buildInvestigation as buildInvestigationItem } from "../../lib/__fixtures__/investigations";
import type { InvestigationListItem } from "../../lib/aqua-types";
import { buildAttentionItems } from "./needs-attention";

const NOW = Date.parse("2026-12-05T12:00:00Z");

function buildInvestigation(
  id: string,
  windowStart: string,
  windowEnd: string,
  overrides: Partial<InvestigationListItem> = {},
): InvestigationListItem {
  return buildInvestigationItem({
    investigation_id: id,
    created_at: windowEnd,
    finished_at: windowEnd,
    window_start: windowStart,
    window_end: windowEnd,
    elapsed_seconds: 60,
    ...overrides,
  });
}

/** Two finished investigations with the window Dec 4, 6 AM to 12 PM
 *  between them. */
const AROUND_GAP = [
  buildInvestigation(
    "done-late",
    "2026-12-04T12:00:00Z",
    "2026-12-04T18:00:00Z",
  ),
  buildInvestigation(
    "done-early",
    "2026-12-04T00:00:00Z",
    "2026-12-04T06:00:00Z",
  ),
];

function readUnread(
  inFlight: readonly InvestigationListItem[],
  newest: readonly InvestigationListItem[],
) {
  return (
    buildAttentionItems(inFlight, newest, NOW).find(
      (item) => item.kind === "unread",
    ) ?? null
  );
}

describe("buildAttentionItems", () => {
  it("names a window between two finished investigations that nothing read", () => {
    const unread = readUnread([], AROUND_GAP);
    expect(unread?.title).toBe("Dec 4, 6 AM – 12 PM was never read.");
    expect(unread?.icon).toBe("warning");
    // No investigation has this window: the row is text.
    expect(unread?.investigationId).toBeNull();
    // Windows that touch leave no gap.
    expect(
      readUnread(
        [],
        [
          ...AROUND_GAP,
          buildInvestigation(
            "done-middle",
            "2026-12-04T06:00:00Z",
            "2026-12-04T12:00:00Z",
          ),
        ],
      ),
    ).toBeNull();
  });

  it("does not call a window unread that a longer finished window covers", () => {
    // A catch-up window from 0:00 to 18:00 holds the short window from
    // 15:00 to 17:00 and reaches back to the window that ends at 6:00.
    const covered = [
      buildInvestigation(
        "done-catch-up",
        "2026-12-04T00:00:00Z",
        "2026-12-04T18:00:00Z",
      ),
      buildInvestigation(
        "done-short",
        "2026-12-04T15:00:00Z",
        "2026-12-04T17:00:00Z",
      ),
      buildInvestigation(
        "done-early",
        "2026-12-04T00:00:00Z",
        "2026-12-04T06:00:00Z",
      ),
    ];
    expect(readUnread([], covered)).toBeNull();
    // A gap before the long window is still named, from its start.
    expect(
      readUnread(
        [],
        [
          ...covered.slice(0, 2),
          buildInvestigation(
            "done-day-before",
            "2026-12-03T12:00:00Z",
            "2026-12-03T18:00:00Z",
          ),
        ],
      )?.title,
    ).toBe("Dec 3, 6 PM – Dec 4, 12 AM was never read.");
  });

  it("does not call a window unread while an automatic investigation in flight reads it", () => {
    const running = buildInvestigation(
      "running-1",
      "2026-12-04T06:00:00Z",
      "2026-12-04T12:00:00Z",
      {
        status: "running",
        finished_at: null,
        created_at: "2026-12-05T11:59:00Z",
      },
    );
    expect(readUnread([running], AROUND_GAP)).toBeNull();
    // One that reads a part of the window, or that a user started, does not
    // cover it.
    expect(
      readUnread(
        [{ ...running, window_end: "2026-12-04T09:00:00Z" }],
        AROUND_GAP,
      )?.title,
    ).toBe("Dec 4, 6 AM – 12 PM was never read.");
    expect(
      readUnread([{ ...running, trigger_type: "manual" }], AROUND_GAP)?.title,
    ).toBe("Dec 4, 6 AM – 12 PM was never read.");
  });

  it("does not call a window unread while two investigations in flight read it together", () => {
    const first = buildInvestigation(
      "running-1",
      "2026-12-04T06:00:00Z",
      "2026-12-04T09:00:00Z",
      {
        status: "running",
        finished_at: null,
        created_at: "2026-12-05T11:58:00Z",
      },
    );
    const second = buildInvestigation(
      "running-2",
      "2026-12-04T09:00:00Z",
      "2026-12-04T12:00:00Z",
      {
        status: "pending",
        finished_at: null,
        created_at: "2026-12-05T11:59:00Z",
      },
    );
    // Each reads one half; together they reach from the start to the end,
    // in whatever order the list holds them.
    expect(readUnread([first, second], AROUND_GAP)).toBeNull();
    expect(readUnread([second, first], AROUND_GAP)).toBeNull();
    // A hole between the two, or a part left at the end: the window is not
    // being read.
    expect(
      readUnread(
        [first, { ...second, window_start: "2026-12-04T10:00:00Z" }],
        AROUND_GAP,
      )?.title,
    ).toBe("Dec 4, 6 AM – 12 PM was never read.");
    expect(
      readUnread(
        [first, { ...second, window_end: "2026-12-04T11:00:00Z" }],
        AROUND_GAP,
      )?.title,
    ).toBe("Dec 4, 6 AM – 12 PM was never read.");
  });

  it("links the row to the investigation that failed on exactly that window", () => {
    const failed = buildInvestigation(
      "failed-on-gap",
      "2026-12-04T06:00:00Z",
      "2026-12-04T12:00:00Z",
      { status: "failed", error: "quota exceeded" },
    );
    expect(readUnread([], [...AROUND_GAP, failed])?.investigationId).toBe(
      "failed-on-gap",
    );
    // A failure on another window is not the reason of this gap.
    expect(
      readUnread(
        [],
        [...AROUND_GAP, { ...failed, window_end: "2026-12-04T11:00:00Z" }],
      )?.investigationId,
    ).toBeNull();
  });

  it("names only a gap that ends inside the 14 days of the page", () => {
    // The period starts on Nov 22: a gap that ended on Nov 21 is outside.
    const old = [
      buildInvestigation(
        "old-late",
        "2026-11-21T12:00:00Z",
        "2026-11-21T18:00:00Z",
      ),
      buildInvestigation(
        "old-early",
        "2026-11-21T00:00:00Z",
        "2026-11-21T06:00:00Z",
      ),
    ];
    expect(readUnread([], old)).toBeNull();
    // A gap that began before the period and ends inside it is named.
    const across = [
      buildInvestigation(
        "in-period",
        "2026-11-22T06:00:00Z",
        "2026-11-22T12:00:00Z",
      ),
      buildInvestigation(
        "before",
        "2026-11-21T12:00:00Z",
        "2026-11-21T18:00:00Z",
      ),
    ];
    expect(readUnread([], across)?.title).toBe(
      "Nov 21, 6 PM – Nov 22, 6 AM was never read.",
    );
    // The newest gap is named when an older one is outside the period.
    expect(readUnread([], [...AROUND_GAP, ...old])?.title).toBe(
      "Dec 4, 6 AM – 12 PM was never read.",
    );
  });

  it("says At least only when the full list of newest investigations holds no finished one", () => {
    const fail = (index: number) => {
      const minute = String(index).padStart(2, "0");
      return buildInvestigation(
        `failed-${minute}`,
        "2026-12-05T06:00:00Z",
        `2026-12-05T10:${minute}:00Z`,
        { status: "failed", error: "timeout" },
      );
    };
    const readFailing = (count: number) =>
      buildAttentionItems(
        [],
        Array.from({ length: count }, (_, index) => fail(index)),
        NOW,
      ).find((item) => item.kind === "failing")?.title;
    // Two failures are all the agent has: the count is exact.
    expect(readFailing(2)).toBe(
      "2 automatic investigations failed since Dec 5, 10:00 AM.",
    );
    // A full list may be cut before the first failure.
    expect(readFailing(50)).toBe(
      "At least 50 automatic investigations failed since Dec 5, 10:00 AM.",
    );
  });
});
