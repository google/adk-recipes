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

/** The investigation-level facts the table and the detail header share. */
import { describe, expect, it } from "vitest";

import { counters } from "../__fixtures__/counters";
import {
  ABSENT,
  computePassRate,
  describeNoCounts,
  describeProgress,
  extractCurrentProgress,
  extractReviewFocus,
  formatInstant,
  formatInvestigationStateWord,
  isAmbient,
  isCancellable,
  isPastDue,
  renderMemoryTruncatedText,
  renderScheduledText,
  resolveRowStateHint,
  resolveTriggerKind,
  TRIGGER_HINTS,
  TRIGGER_KINDS,
  TRIGGER_NAMES,
} from "../investigation-summary";

describe("formatInstant", () => {
  it("is absent for a missing timestamp", () => {
    expect(formatInstant(null)).toBe(ABSENT);
    expect(formatInstant("")).toBe(ABSENT);
  });

  it("passes an unparsable value through rather than hiding it", () => {
    expect(formatInstant("not a date")).toBe("not a date");
  });
});

describe("passRate", () => {
  const done = (c: Parameters<typeof counters>[0]) => ({
    status: "done",
    counters: counters(c),
  });

  it("is the share of judged trajectories that passed, leaving eval-service errors out", () => {
    expect(
      computePassRate(
        done({
          trajectories_eval_passed: 30,
          trajectories_eval_failed: 10,
          trajectories_eval_errored: 5,
        }),
      ),
    ).toBe(0.75);
  });

  it("is estimated for all traffic when the investigation recorded estimates", () => {
    // Weighted sampling over-represents failures: the sample passes 30 of 40,
    // the window an estimated 900 of 1,000.
    expect(
      computePassRate(
        done({
          trajectories_evaluated: 40,
          trajectories_eval_passed: 30,
          trajectories_eval_failed: 10,
          estimated_trajectories_eval_passed: 900,
          estimated_trajectories_eval_failed: 100,
        }),
      ),
    ).toBe(0.9);
  });

  it("is null when nothing was judged, or when the row names a state instead", () => {
    expect(computePassRate(done({ trajectories_eval_errored: 5 }))).toBeNull();
    expect(computePassRate(done({}))).toBeNull();
    expect(
      computePassRate({
        status: "failed",
        error: "boom",
        counters: counters({ trajectories_eval_passed: 3 }),
      }),
    ).toBeNull();
  });
});

describe("isAmbient", () => {
  it("counts scheduled sweeps, task fires and records older than the trigger", () => {
    for (const trigger_type of [
      "scheduled",
      "task_fire",
      "",
      null,
      undefined,
    ]) {
      expect(isAmbient({ trigger_type }), String(trigger_type)).toBe(true);
    }
  });

  it("leaves out manual and custom investigations, which choose their own window or sample", () => {
    expect(isAmbient({ trigger_type: "manual" })).toBe(false);
    expect(isAmbient({ trigger_type: "Custom" })).toBe(false);
  });
});

describe("formatInvestigationStateWord", () => {
  const recent = new Date().toISOString();
  const NO_DATA = "Not found: Table p:d.t was not found";

  it.each([
    [{ status: "skipped", error: "boom" }, "skipped"],
    [{ status: "cancelled" }, "cancelled"],
    [{ status: "done", error: "boom" }, "failed"],
    [{ status: "failed", error: NO_DATA }, "no data"],
    [{ status: "failed" }, "failed"],
    [{ status: "running", created_at: "2020-01-01T00:00:00Z" }, "stalled"],
    [{ status: "running", created_at: recent }, "running"],
    [{ status: "PENDING", created_at: recent }, "pending"],
    // Waiting for its trigger is not stalling, however long the delay is.
    [{ status: "scheduled", created_at: "2020-01-01T00:00:00Z" }, "waiting"],
    [{ status: "done", counters: counters({}) }, "no trajectories evaluated"],
    [{ status: "done" }, "no trajectories evaluated"],
  ])("names the state of %j as %s", (investigation, word) => {
    expect(formatInvestigationStateWord(investigation)).toBe(word);
  });

  it("is null for an investigation with evaluated trajectories, whose counts say more", () => {
    expect(
      formatInvestigationStateWord({
        status: "done",
        counters: counters({ trajectories_eval_failed: 1 }),
      }),
    ).toBeNull();
  });
});

describe("a scheduled investigation", () => {
  const due = "2026-10-07T17:15:00Z";
  const investigation = { status: "scheduled", due_at: due };
  const before = Date.parse(due) - 60_000;
  const after = Date.parse(due) + 60_000;

  it("says when it starts and why it waits", () => {
    const text = renderScheduledText(investigation, before);
    expect(text).toContain(`Starts at ${formatInstant(due)}`);
    expect(text).toContain("After a deployment of the agent");
    // What accumulates is named as a reader knows it.
    expect(text).toContain(
      "the trajectories of the new revision can accumulate",
    );
  });

  it("says the rest without the moment when the record has no due time", () => {
    expect(
      renderScheduledText({ ...investigation, due_at: null }, before),
    ).toBe(
      "Not started yet. After a deployment of the agent, AQuA waits so that the trajectories of the new revision can accumulate.",
    );
  });

  it("prints the due time in the time zone it is given", () => {
    expect(formatInstant(due, "UTC")).toBe("Oct 7, 5:15 PM");
    expect(formatInstant(due, "Asia/Tokyo")).toBe("Oct 8, 2:15 AM");
    expect(renderScheduledText(investigation, before, "UTC")).toContain(
      "Starts at Oct 7, 5:15 PM.",
    );
    expect(renderScheduledText(investigation, after, "UTC")).toBe(
      "Was due to start at Oct 7, 5:15 PM and has not started yet.",
    );
    expect(resolveRowStateHint(investigation, before, "Asia/Tokyo")).toContain(
      "Starts at Oct 8, 2:15 AM.",
    );
  });

  it("says it is late once its due time has passed", () => {
    expect(isPastDue(investigation, before)).toBe(false);
    expect(isPastDue(investigation, after)).toBe(true);
    expect(renderScheduledText(investigation, after)).toContain(
      "has not started yet",
    );
  });

  it("is never past due without a due time, or once it has moved on", () => {
    expect(isPastDue({ status: "scheduled" }, after)).toBe(false);
    expect(isPastDue({ status: "pending", due_at: due }, after)).toBe(false);
    expect(
      renderScheduledText({ status: "pending", due_at: due }, after),
    ).toBeNull();
  });

  it("has no counts because it has not started", () => {
    expect(describeNoCounts(investigation)).toContain("has not started");
  });
});

describe("a running investigation's progress", () => {
  const NOW = Date.parse("2026-09-14T08:00:00Z");
  const review = {
    stage: "Session review",
    evaluated: 45,
    total: 205,
    findings: 12,
    updated_at: "2026-09-14T07:58:00Z",
  };
  // Two hours in, and still saying how far it got: a long investigation.
  const running = {
    status: "running",
    created_at: "2026-09-14T06:00:00Z",
    progress: review,
  };

  it("is the newest stage row while the investigation is in flight", () => {
    expect(extractCurrentProgress(running, NOW)).toBe(review);
  });

  it("is unknown before the first stage row and once the investigation settles", () => {
    expect(
      extractCurrentProgress({ ...running, progress: null }, NOW),
    ).toBeNull();
    expect(
      extractCurrentProgress({ ...running, status: "done" }, NOW),
    ).toBeNull();
  });

  it("is not claimed for a stalled investigation, whose last row says nothing about now", () => {
    const stale = { ...review, updated_at: "2026-09-14T07:00:00Z" };
    expect(
      extractCurrentProgress({ ...running, progress: stale }, NOW),
    ).toBeNull();
  });

  it("names each count its stage has, in words", () => {
    expect(describeProgress(review)).toBe(
      "45 of 205 trajectories, 12 findings",
    );
    const at = review.updated_at;
    expect(
      describeProgress({ stage: "Clustering", findings: 1, updated_at: at }),
    ).toBe("1 finding");
    expect(
      describeProgress({ stage: "Verification", clusters: 3, updated_at: at }),
    ).toBe("3 candidate insights");
  });
});

describe("resolveTriggerKind", () => {
  it("calls an investigation a user started manual, and one started in a chat custom, whatever the case", () => {
    for (const trigger_type of ["MANUAL", "manual"]) {
      expect(resolveTriggerKind({ trigger_type }), trigger_type).toBe("manual");
    }
    for (const trigger_type of ["Custom", "custom"]) {
      expect(resolveTriggerKind({ trigger_type }), trigger_type).toBe("custom");
    }
  });

  it("has four kinds, each with the product's name and a hint without 'your agent'", () => {
    expect(TRIGGER_KINDS.map((kind) => TRIGGER_NAMES[kind])).toEqual([
      "Scheduled",
      "After deployment",
      "Manual",
      "Custom",
    ]);
    expect(TRIGGER_HINTS.manual).toBe(
      "Started by a user with Run investigation or the command line.",
    );
    expect(TRIGGER_HINTS.custom).toBe(
      "Started in a chat, on trajectories a user chose or with an evaluation focus.",
    );
    // An investigation after a deployment waits for its due time: its hint
    // names no start.
    expect(TRIGGER_HINTS.after_deployment).toBe(
      "Follows a deployment of the agent.",
    );
    for (const kind of TRIGGER_KINDS) {
      expect(TRIGGER_HINTS[kind]).not.toContain("your agent");
    }
  });

  it("counts the scheduled and the after-deployment kinds as automatic", () => {
    expect(
      ["scheduled", "task_fire", "manual", "custom"].map((trigger_type) =>
        isAmbient({ trigger_type }),
      ),
    ).toEqual([true, true, false, false]);
  });

  it("calls the notice of a deployment and its delayed trigger after deployment", () => {
    for (const trigger_type of ["task_fire", "update", "Task_Fire"]) {
      expect(resolveTriggerKind({ trigger_type }), trigger_type).toBe(
        "after_deployment",
      );
    }
  });

  it("calls every other trigger scheduled, an absent or unknown one included", () => {
    for (const trigger_type of ["scheduled", "", null, undefined, "cron"]) {
      expect(resolveTriggerKind({ trigger_type }), String(trigger_type)).toBe(
        "scheduled",
      );
    }
  });
});

describe("extractReviewFocus", () => {
  it("gives the trimmed focus a custom investigation was started with", () => {
    expect(
      extractReviewFocus({
        custom_overrides: { review_focus: "  refunds  " },
      }),
    ).toBe("refunds");
  });

  it("gives null for an investigation with no focus or no overrides", () => {
    expect(
      extractReviewFocus({ custom_overrides: { review_focus: " " } }),
    ).toBeNull();
    expect(extractReviewFocus({ custom_overrides: null })).toBeNull();
    expect(extractReviewFocus({})).toBeNull();
  });
});

describe("a cancelled investigation", () => {
  const investigation = {
    status: "cancelled",
    error: null,
    counters: counters({}),
  };

  it("says why it has no counts", () => {
    expect(describeNoCounts(investigation)).toBe(
      "No counts: a canceled investigation records none.",
    );
  });
});

describe("isCancellable", () => {
  it.each([
    ["scheduled", true],
    ["pending", true],
    ["RUNNING", true],
    ["done", false],
    ["failed", false],
    ["skipped", false],
    ["cancelled", false],
  ])("is %s -> %s", (status, expected) => {
    expect(isCancellable({ status })).toBe(expected);
  });
});

describe("renderMemoryTruncatedText", () => {
  it("returns null when no sampled trajectories were left unread", () => {
    expect(renderMemoryTruncatedText(counters({}))).toBeNull();
    expect(renderMemoryTruncatedText(undefined)).toBeNull();
  });

  it("names the cause and the unread trajectories: the other counts stand in the summary", () => {
    expect(
      renderMemoryTruncatedText(
        counters({
          trajectories_ingested: 35,
          trajectories_unread: 65,
          trajectories_evaluated: 35,
        }),
      ),
    ).toBe("AQuA neared its memory limit: 65 trajectories were left unread.");
    expect(
      renderMemoryTruncatedText(counters({ trajectories_unread: 1 })),
    ).toBe("AQuA neared its memory limit: 1 trajectory was left unread.");
    expect(
      renderMemoryTruncatedText(counters({ trajectories_unread: 1200 })),
    ).toBe(
      "AQuA neared its memory limit: 1,200 trajectories were left unread.",
    );
  });
});
