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

// The one judgement the lists of investigations rest on.
//
// Both directions mislead a reader, which is why this is pinned rather than
// left to the eye: an investigation wrongly read as settled is missing from
// what runs now, and one wrongly read as in flight is listed as running
// after it died.

import { describe, expect, test } from "vitest";
import {
  hasSettledInvestigation,
  type InvestigationLike,
  inFlightAge,
  isInFlight,
  isScheduledActive,
  isStalled,
  listInFlightInvestigations,
  listOngoingInvestigations,
  listScheduledInvestigations,
  listStalledInvestigations,
  newestFirst,
  POLL_INTERVAL_MS,
  SCHEDULED_GRACE_MS,
  SETTLED_INVESTIGATION_KEYS,
  STALE_AFTER_MS,
} from "../investigation-state";

const NOW = Date.parse("2026-08-28T12:00:00Z");

function buildInvestigation(
  status: string,
  minutesAgo: number,
): InvestigationLike {
  return {
    investigation_id: `${status}-${minutesAgo}`,
    status,
    created_at: new Date(NOW - minutesAgo * 60000).toISOString(),
  };
}

describe("what blocks the button", () => {
  test("pending and running block, done and failed do not", () => {
    expect(isInFlight(buildInvestigation("pending", 1), NOW)).toBe(true);
    expect(isInFlight(buildInvestigation("running", 1), NOW)).toBe(true);
    expect(isInFlight(buildInvestigation("done", 1), NOW)).toBe(false);
    expect(isInFlight(buildInvestigation("failed", 1), NOW)).toBe(false);
  });

  test("the status vocabulary is matched case-insensitively", () => {
    // `format_investigation` lowercases, but the store's enum is upper-case and the
    // record has reached the UI both ways.
    expect(isInFlight(buildInvestigation("PENDING", 1), NOW)).toBe(true);
    expect(isInFlight(buildInvestigation("Running", 1), NOW)).toBe(true);
  });

  test("an unknown or missing status is treated as settled", () => {
    // The status pill falls back to "pending" for anything it does not know,
    // which is fine for a colour and would be a lockout here. `skipped` is a
    // real one it does not know: a sweep that found nothing to do is over.
    expect(isInFlight(buildInvestigation("skipped", 1), NOW)).toBe(false);
    expect(isInFlight(buildInvestigation("cancelled", 1), NOW)).toBe(false);
    expect(isInFlight({ investigation_id: "x" }, NOW)).toBe(false);
    expect(isInFlight(null, NOW)).toBe(false);
  });
});

describe("when we stop believing a record", () => {
  test("an investigation pending for longer than the stale window stops blocking", () => {
    expect(isInFlight(buildInvestigation("pending", 29), NOW)).toBe(true);
    expect(isInFlight(buildInvestigation("pending", 31), NOW)).toBe(false);
    // The boundary itself still blocks: only *past* the window is it abandoned.
    expect(
      isInFlight(buildInvestigation("pending", STALE_AFTER_MS / 60000), NOW),
    ).toBe(true);
  });

  test("an investigation with no usable timestamp blocks regardless of age", () => {
    expect(isInFlight({ status: "pending" }, NOW)).toBe(true);
    expect(
      isInFlight({ status: "running", created_at: "not a date" }, NOW),
    ).toBe(true);
  });

  test("window_end stands in for a record with no created_at", () => {
    const legacy = {
      status: "pending",
      window_end: new Date(NOW - 60000).toISOString(),
    };
    const old = {
      status: "pending",
      window_end: new Date(NOW - 3600000).toISOString(),
    };
    expect(isInFlight(legacy, NOW)).toBe(true);
    expect(isInFlight(old, NOW)).toBe(false);
  });

  test("a stage row is a sign of life, so a long investigation still writing them blocks", () => {
    // Started two hours ago, and its sweep wrote how far it got a minute ago:
    // a long investigation, not an abandoned one.
    const long = {
      ...buildInvestigation("running", 120),
      progress: { updated_at: new Date(NOW - 60000).toISOString() },
    };
    expect(isInFlight(long, NOW)).toBe(true);
    expect(isStalled(long, NOW)).toBe(false);

    // Silent for longer than the window, it is written off like any other.
    const silent = {
      ...long,
      progress: { updated_at: new Date(NOW - 31 * 60000).toISOString() },
    };
    expect(isInFlight(silent, NOW)).toBe(false);
    expect(isStalled(silent, NOW)).toBe(true);
  });

  test("a clock behind the server does not expire a fresh investigation", () => {
    // The record's timestamps are the server's UTC; a client clock a few
    // minutes behind makes a just-created investigation look like it starts in
    // the future.
    const future = {
      status: "pending",
      created_at: new Date(NOW + 120000).toISOString(),
    };
    expect(isInFlight(future, NOW)).toBe(true);
  });
});

describe("over a list", () => {
  test("listInFlightInvestigations counts only the unsettled ones", () => {
    const investigations = [
      buildInvestigation("done", 5),
      buildInvestigation("pending", 2),
      buildInvestigation("failed", 90),
      buildInvestigation("running", 1),
    ];
    expect(
      listInFlightInvestigations(investigations, NOW).map((r) => r.status),
    ).toEqual(["pending", "running"]);
    expect(listInFlightInvestigations([], NOW)).toEqual([]);
    expect(listInFlightInvestigations(null, NOW)).toEqual([]);
  });

  test("a written-off investigation is stalled, and only an unsettled one can be", () => {
    // The pair has to partition the unsettled investigations: one of them
    // explains the disabled button, the other explains why it is *not*
    // disabled, and an investigation that fell into neither would leave the
    // free button beside a "running" row with nothing saying why -- the thing
    // this exists to prevent.
    const wedged = buildInvestigation("running", 90);
    expect(isInFlight(wedged, NOW)).toBe(false);
    expect(isStalled(wedged, NOW)).toBe(true);

    const live = buildInvestigation("pending", 2);
    expect(isInFlight(live, NOW)).toBe(true);
    expect(isStalled(live, NOW)).toBe(false);

    expect(isStalled(buildInvestigation("done", 900), NOW)).toBe(false);
    expect(isStalled(buildInvestigation("failed", 900), NOW)).toBe(false);
    expect(
      listStalledInvestigations(
        [buildInvestigation("done", 1), wedged, live],
        NOW,
      ).map((r) => r.investigation_id),
    ).toEqual([wedged.investigation_id]);
  });

  test("newestFirst sorts by time, not text, and puts the undated last, in the order given", () => {
    // "+00:00" sorts after "Z" as text, which would put 06:00 above 07:00.
    const investigations: InvestigationLike[] = [
      { investigation_id: "undated" },
      { investigation_id: "six", created_at: "2026-09-30T06:00:00+00:00" },
      { investigation_id: "unparsable", created_at: "not a date" },
      { investigation_id: "seven", created_at: "2026-09-30T07:00:00Z" },
      { investigation_id: "legacy", window_end: "2026-09-30T08:00:00Z" },
    ];
    expect(newestFirst(investigations).map((r) => r.investigation_id)).toEqual([
      "legacy",
      "seven",
      "six",
      "undated",
      "unparsable",
    ]);
    expect(investigations[0].investigation_id).toBe("undated");
  });
});

describe("what it says", () => {
  test("the age of an unfinished investigation is coarse", () => {
    expect(inFlightAge(buildInvestigation("running", 0), NOW)).toBe(
      "under a minute",
    );
    expect(inFlightAge(buildInvestigation("running", 45), NOW)).toBe("45m");
    expect(inFlightAge(buildInvestigation("running", 60), NOW)).toBe("1h");
    expect(inFlightAge(buildInvestigation("running", 6 * 60), NOW)).toBe("6h");
    expect(inFlightAge(buildInvestigation("running", 3 * 24 * 60), NOW)).toBe(
      "3d",
    );
    expect(inFlightAge({ status: "running" }, NOW)).toBe("");
  });

  test("the age counts from the last time the investigation said how far it got", () => {
    // "No update for 45m", not for the six hours since it started.
    const stuck = {
      ...buildInvestigation("running", 6 * 60),
      progress: { updated_at: new Date(NOW - 45 * 60000).toISOString() },
    };
    expect(inFlightAge(stuck, NOW)).toBe("45m");
  });

  test("the lists are read again every 30s while something runs", () => {
    expect(POLL_INTERVAL_MS).toBe(30000);
  });
});

describe("scheduled and ongoing investigations", () => {
  test("a scheduled investigation is active until SCHEDULED_GRACE_MS past due_at", () => {
    const upcoming = {
      investigation_id: "s1",
      status: "scheduled",
      due_at: new Date(NOW + 15 * 60_000).toISOString(),
    };
    const withinGrace = {
      investigation_id: "s2",
      status: "scheduled",
      due_at: new Date(NOW - SCHEDULED_GRACE_MS + 60_000).toISOString(),
    };
    const overdue = {
      investigation_id: "s3",
      status: "scheduled",
      due_at: new Date(NOW - SCHEDULED_GRACE_MS - 60_000).toISOString(),
    };
    expect(isScheduledActive(upcoming, NOW)).toBe(true);
    expect(isScheduledActive(withinGrace, NOW)).toBe(true);
    expect(isScheduledActive(overdue, NOW)).toBe(false);
    expect(
      listScheduledInvestigations([upcoming, overdue], NOW).map(
        (r) => r.investigation_id,
      ),
    ).toEqual(["s1"]);
  });

  test("listOngoingInvestigations combines non-stale in-flight and active scheduled runs", () => {
    const running = buildInvestigation("running", 2);
    const stale = buildInvestigation("pending", 90);
    const scheduled = {
      investigation_id: "sched-1",
      status: "scheduled",
      created_at: new Date(NOW - 60_000).toISOString(),
      due_at: new Date(NOW + 10 * 60_000).toISOString(),
    };
    expect(
      listOngoingInvestigations([stale, running, scheduled], NOW).map(
        (r) => r.investigation_id,
      ),
    ).toEqual(["sched-1", running.investigation_id]);
  });

  test("sees an investigation leave the running set while another is still in flight", () => {
    const ids = (...list: string[]) => new Set(list);
    // Two running, one finishes: the count stays above zero.
    expect(hasSettledInvestigation(ids("a", "b"), ids("b"))).toBe(true);
    expect(hasSettledInvestigation(ids("a"), ids())).toBe(true);
    // One finishes while another starts: the count does not move at all.
    expect(hasSettledInvestigation(ids("a"), ids("c"))).toBe(true);
    expect(hasSettledInvestigation(ids("a"), ids("a", "b"))).toBe(false);
    expect(hasSettledInvestigation(ids(), ids("a"))).toBe(false);
    expect(hasSettledInvestigation(ids(), ids())).toBe(false);
    // The entries of one insight and of one investigation are refreshed too.
    expect(SETTLED_INVESTIGATION_KEYS).toEqual(
      expect.arrayContaining(["insights", "insight", "investigation"]),
    );
  });
});
