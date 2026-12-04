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
 * The investigation-level facts the table and the detail header share.
 *
 * `hasFailures` decides what the "only with failures" filter keeps on the
 * investigations table; `metricsAllPassed` checks positive evidence that every
 * evaluated trace passed.
 */
import { describe, expect, it } from "vitest";

import { counters } from "../__fixtures__/counters";
import {
  ABSENT,
  agentLabel,
  describeProgress,
  extractCurrentProgress,
  formatInstant,
  hasFailures,
  extractReviewFocus,
  isAmbient,
  isCancellable,
  resolveTriggerKind,
  isPastDue,
  metricsAllPassed,
  noCountsText,
  passRate,
  formatInvestigationStateWord,
  renderMemoryTruncatedText,
  renderScheduledText,
  telemetryWindow,
  windowLength,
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
      passRate(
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
      passRate(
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
    expect(passRate(done({ trajectories_eval_errored: 5 }))).toBeNull();
    expect(passRate(done({}))).toBeNull();
    expect(
      passRate({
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

describe("windowLength", () => {
  /** An investigation that started at `created`, over the window
   *  `[from, to]`. */
  const sweep = (from: string, to: string, created: string | null = to) => ({
    window_start: from,
    window_end: to,
    created_at: created,
  });

  it("gives the length of a window that ends when its investigation started", () => {
    expect(
      windowLength(sweep("2026-09-29T18:00:00Z", "2026-09-30T00:00:00Z")),
    ).toBe("6h");
    // The seconds between deriving the window and writing the record.
    expect(
      windowLength(
        sweep(
          "2026-09-29T18:00:00Z",
          "2026-09-30T00:00:00Z",
          "2026-09-30T00:00:22Z",
        ),
      ),
    ).toBe("6h");
  });

  it("rounds the length coarsely: minutes, then hours, then days", () => {
    expect(
      windowLength(sweep("2026-09-30T00:15:00Z", "2026-09-30T01:00:00Z")),
    ).toBe("45m");
    expect(
      windowLength(sweep("2026-09-29T00:00:00Z", "2026-09-30T06:00:00Z")),
    ).toBe("30h");
    expect(
      windowLength(sweep("2026-09-23T00:00:00Z", "2026-09-30T00:00:00Z")),
    ).toBe("7d");
  });

  it("gives none for a window that ends away from its investigation's start", () => {
    // A backfill: the window is last week, the investigation is today.
    expect(
      windowLength(
        sweep(
          "2026-09-20T00:00:00Z",
          "2026-09-21T00:00:00Z",
          "2026-09-30T09:00:00Z",
        ),
      ),
    ).toBeNull();
  });

  it("gives none for a window missing a bound", () => {
    expect(
      windowLength({
        window_end: "2026-09-30T00:00:00Z",
        created_at: "2026-09-30T00:00:00Z",
      }),
    ).toBeNull();
    expect(windowLength({})).toBeNull();
  });

  it("takes a record with no created_at to have started when its window ended", () => {
    expect(
      windowLength(sweep("2026-09-29T18:00:00Z", "2026-09-30T00:00:00Z", null)),
    ).toBe("6h");
  });
});

describe("telemetryWindow", () => {
  it("joins the two bounds with an en dash", () => {
    expect(
      telemetryWindow({
        window_start: "2026-09-13T00:00:00Z",
        window_end: "2026-09-14T00:00:00Z",
      }),
    ).toContain(" – ");
  });

  it("is absent only when neither bound is recorded", () => {
    expect(telemetryWindow({})).toBe(ABSENT);
  });

  it("still reports the half it knows", () => {
    const half = telemetryWindow({ window_end: "2026-09-14T00:00:00Z" });
    expect(half).not.toBe(ABSENT);
    expect(half.startsWith(ABSENT)).toBe(true);
  });
});

describe("agentLabel", () => {
  it("names an agent-less record", () => {
    expect(agentLabel({ observed_agent_key: "" })).toBe("(unnamed agent)");
    expect(agentLabel({})).toBe("(unnamed agent)");
  });
});

describe("metricsAllPassed", () => {
  it("is true for a done investigation whose counters show a clean sweep", () => {
    expect(
      metricsAllPassed({
        status: "done",
        counters: counters({
          trajectories_evaluated: 3,
          trajectories_eval_passed: 3,
        }),
      }),
    ).toBe(true);
  });

  it("is false when anything failed or errored", () => {
    expect(
      metricsAllPassed({
        status: "done",
        counters: counters({
          trajectories_evaluated: 3,
          trajectories_eval_passed: 2,
          trajectories_eval_failed: 1,
        }),
      }),
    ).toBe(false);
    expect(
      metricsAllPassed({
        status: "done",
        counters: counters({
          trajectories_evaluated: 3,
          trajectories_eval_passed: 2,
          trajectories_eval_errored: 1,
        }),
      }),
    ).toBe(false);
  });

  it("is false for an investigation that evaluated nothing", () => {
    // Zero evaluated is not a pass; hiding it would be the filter claiming a
    // clean sweep it never saw.
    expect(
      metricsAllPassed({
        status: "done",
        counters: counters({ trajectories_scanned: 9 }),
      }),
    ).toBe(false);
  });

  it("is false for an investigation still in flight, however clean it looks", () => {
    expect(
      metricsAllPassed({
        status: "running",
        counters: counters({
          trajectories_evaluated: 3,
          trajectories_eval_passed: 3,
        }),
      }),
    ).toBe(false);
  });

  it("is false for a done investigation that carries an error", () => {
    expect(
      metricsAllPassed({
        status: "done",
        error: "BigQuery said no",
        counters: counters({
          trajectories_evaluated: 3,
          trajectories_eval_passed: 3,
        }),
      }),
    ).toBe(false);
  });

  it("falls back to the metric tallies for a record with no counters", () => {
    expect(
      metricsAllPassed({
        status: "done",
        metrics_passed: 4,
        metrics_failed: 0,
        metrics_errored: 0,
      }),
    ).toBe(true);
    expect(
      metricsAllPassed({
        status: "done",
        metrics_passed: 4,
        metrics_failed: 1,
        metrics_errored: 0,
      }),
    ).toBe(false);
  });

  it("is false when neither source can answer", () => {
    expect(metricsAllPassed({ status: "done" })).toBe(false);
  });
});

describe("hasFailures", () => {
  it("is false for an idle done sweep whose counters are all zero", () => {
    expect(
      hasFailures({
        status: "done",
        error: null,
        counters: counters({}),
        metrics_passed: 0,
        metrics_failed: 0,
        metrics_errored: 0,
      }),
    ).toBe(false);
  });

  it("is false for a done sweep where every evaluated trace passed", () => {
    expect(
      hasFailures({
        status: "done",
        error: null,
        counters: counters({
          trajectories_scanned: 5,
          trajectories_evaluated: 5,
          trajectories_eval_passed: 5,
        }),
        metrics_passed: 15,
        metrics_failed: 0,
      }),
    ).toBe(false);
  });

  it("is false when candidate clusters were all rejected by verification", () => {
    expect(
      hasFailures({
        status: "done",
        error: null,
        counters: counters({
          trajectories_scanned: 5,
          trajectories_evaluated: 5,
          trajectories_eval_passed: 5,
          clusters_created: 2,
          clusters_rejected: 2,
          clusters_verified: 0,
        }),
      }),
    ).toBe(false);
  });

  it("is false for duplicate-trigger skipped investigations and empty-deployment no-data errors", () => {
    expect(
      hasFailures({
        status: "skipped",
        error: "duplicate trigger; skipped",
        counters: counters({}),
      }),
    ).toBe(false);
    expect(
      hasFailures({
        status: "failed",
        error:
          "NotFound: 404 Table project:dataset.spans was not found in location us-east1",
        counters: counters({}),
      }),
    ).toBe(false);
  });

  it("is true when a sweep failed, stalled, or recorded a real error", () => {
    expect(hasFailures({ status: "failed", counters: counters({}) })).toBe(
      true,
    );
    expect(
      hasFailures({
        status: "done",
        error: "BigQuery timeout",
        counters: counters({}),
      }),
    ).toBe(true);
    expect(
      hasFailures({
        status: "running",
        created_at: "2020-01-01T00:00:00Z",
        counters: counters({}),
      }),
    ).toBe(true);
  });

  it("is true when traces were scanned in the window but none survived to evaluation", () => {
    expect(
      hasFailures({
        status: "done",
        counters: counters({
          trajectories_scanned: 9,
          trajectories_evaluated: 0,
        }),
      }),
    ).toBe(true);
  });

  it("is true when any trace failed evaluation, produced insights, or failed legacy metrics", () => {
    expect(
      hasFailures({
        status: "done",
        counters: counters({
          trajectories_evaluated: 5,
          trajectories_eval_passed: 2,
          trajectories_eval_failed: 3,
        }),
      }),
    ).toBe(true);
    expect(
      hasFailures({
        status: "done",
        counters: counters({ insights_created: 1 }),
      }),
    ).toBe(true);
    expect(
      hasFailures({
        status: "done",
        metrics_passed: 4,
        metrics_failed: 1,
        metrics_errored: 0,
      }),
    ).toBe(true);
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
    [{ status: "scheduled", created_at: "2020-01-01T00:00:00Z" }, "scheduled"],
    [{ status: "done", counters: counters({}) }, "no trajectories evaluated"],
    [{ status: "done" }, "no trajectories evaluated"],
  ])("names the state of %j as %s", (investigation, word) => {
    expect(formatInvestigationStateWord(investigation)).toBe(word);
  });

  it("is null for an investigation with evaluated traces, whose counts say more", () => {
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
    expect(text).toContain("redeployed");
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
    expect(noCountsText(investigation)).toContain("has not started");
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
    ).toBe("3 clusters");
  });
});

describe("resolveTriggerKind", () => {
  it("tells custom and manual investigations apart, whatever their case", () => {
    expect(resolveTriggerKind({ trigger_type: "Custom" })).toBe("custom");
    expect(resolveTriggerKind({ trigger_type: "MANUAL" })).toBe("manual");
  });

  it("calls every other trigger ambient, an absent one included", () => {
    for (const trigger_type of ["scheduled", "task_fire", "update", "", null]) {
      expect(resolveTriggerKind({ trigger_type }), String(trigger_type)).toBe(
        "ambient",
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

  it("is not a failure", () => {
    expect(hasFailures(investigation)).toBe(false);
  });

  it("says why it has no counts", () => {
    expect(noCountsText(investigation)).toBe(
      "No counts: a cancelled investigation records none.",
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

  it("explains how many sampled trajectories were left unread and evaluated", () => {
    expect(
      renderMemoryTruncatedText(
        counters({
          trajectories_ingested: 35,
          trajectories_unread: 65,
          trajectories_evaluated: 35,
        }),
      ),
    ).toBe(
      "65 of 100 sampled trajectories were left unread so the 35 already in memory could finish evaluation.",
    );
  });

  it("includes memory-truncated investigations in hasFailures", () => {
    expect(
      hasFailures({
        status: "done",
        counters: counters({
          trajectories_ingested: 35,
          trajectories_unread: 65,
          trajectories_evaluated: 35,
          trajectories_eval_passed: 35,
        }),
      }),
    ).toBe(true);
  });
});
