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

import { afterEach, describe, expect, it, vi } from "vitest";
import { HttpError, ReadTimeoutError } from "../aqua-types";
import {
  describeFailure,
  formatActionFailure,
  formatActionFailureSnackbar,
  formatFailureSnackbar,
  isNoData,
  isNotFoundError,
} from "../failure";

/** The real failure message, verbatim apart from the truncated
 *  STRUCT — a deployment whose export table has never carried the column the
 *  sweep's query names. */
const MISSING_COLUMN =
  "400 Field name service_version does not exist in STRUCT<" +
  "gen_ai_trajectory_id STRING, gen_ai_agent_name STRING, ...> at [28:24]; " +
  "reason: invalidQuery, location: query Location: us-east1 " +
  "Job ID: ec82f7d4-4840-4792-b96e-986cafe20481";

describe("describeFailure", () => {
  it("reads a column BigQuery has not inferred yet as an empty deployment", () => {
    const failure = describeFailure(new Error(MISSING_COLUMN));

    expect(failure.kind).toBe("no-data");
    expect(failure.cause).toBe("No trajectories to evaluate yet.");
    // The column is named, so whoever set the sink up knows which signal is
    // missing without opening the detail.
    expect(failure.hint).toContain("service_version");
    expect(failure.hint).toContain("The telemetry table has no");
    expect(failure.hint).toContain("once your agent has served traffic");
    // And the raw text survives for whoever has to debug the sink.
    expect(failure.detail).toBe(MISSING_COLUMN);
  });

  it("reads a table the sink has not created yet as an empty deployment", () => {
    for (const message of [
      "404 Not found: Table my-project:aqua.spans was not found in location US",
      "NotFound: 404 Not found: Dataset my-project:aqua",
    ]) {
      const failure = describeFailure(new Error(message));
      expect(failure.kind).toBe("no-data");
      expect(failure.cause).toBe("No trajectories to evaluate yet.");
      expect(failure.hint).toContain("once your agent has served traffic");
      expect(failure.detail).toBe(message);
    }
  });

  it("reads an engine with no agent on it as a state, not a fault", () => {
    // The first two sentences of `NOT_DEPLOYED` in `ui/routers/runtime.py`,
    // verbatim. `tests/test_ui_investigations.py` pins that wording against
    // the pattern this test exercises.
    const failure = describeFailure(
      new Error(
        "AQuA is not serving its API yet. Its Agent Runtime is still running " +
          "the placeholder image Terraform creates it with, or is rolling " +
          "out a new revision; either takes several minutes.",
      ),
    );

    expect(failure.kind).toBe("pending");
    // The first sentence alone, so a compact pane shows the state without the
    // paragraph behind it.
    expect(failure.cause).toBe("AQuA is not serving its API yet.");
    expect(failure.hint).toContain("placeholder image");
    expect(failure.detail).toBe("");
    // Not an empty deployment: there is nothing to say has no data yet.
    expect(isNoData(failure.cause)).toBe(false);
  });

  it("keeps an unreachable agent and a timeout as failures, and apart", () => {
    // A timeout is worth retrying as-is; an unreachable agent is worth
    // checking the deployment for. Collapsing them throws that away.
    expect(describeFailure(new ReadTimeoutError("/api/stats"))).toMatchObject({
      kind: "error",
      cause: "AQuA did not respond in time.",
    });
    expect(
      describeFailure(new HttpError("/api/stats -> 502", 502)),
    ).toMatchObject({
      kind: "error",
      cause: "couldn't reach AQuA.",
    });
    expect(describeFailure(new TypeError("Failed to fetch"))).toMatchObject({
      kind: "error",
      cause: "couldn't reach AQuA.",
    });
  });

  it("passes an unrecognized fault through as its own message, as a sentence", () => {
    const failure = describeFailure(
      new Error("permission denied on aqua.insights"),
    );
    expect(failure.kind).toBe("error");
    expect(failure.cause).toBe("permission denied on aqua.insights.");
    // Already in `cause`; a disclosure repeating it would be noise.
    expect(failure.detail).toBe("");
  });

  it("does not mistake a genuine BigQuery fault for emptiness", () => {
    // Close to the no-data signatures in wording, and neither is one: the
    // classifier keys on the sink's own two shapes, not on "not found".
    for (const message of [
      "400 Syntax error: Unexpected keyword STRUCT at [3:1]",
      "404 Not found: Job my-project:us-east1.ec82f7d4",
      "403 Access Denied: Table my-project:aqua.spans",
    ]) {
      expect(describeFailure(new Error(message)).kind).toBe("error");
    }
  });

  it("classifies a plain string, which is how an investigation's error arrives", () => {
    // `InvestigationListItem.error` is a JSON string off the wire, not an
    // `Error`.
    expect(isNoData(MISSING_COLUMN)).toBe(true);
    expect(isNoData("the model refused")).toBe(false);
    expect(isNoData(null)).toBe(false);
  });

  it("says something when there is no message at all", () => {
    const failure = describeFailure(new Error(""));
    expect(failure.kind).toBe("error");
    expect(failure.cause).toBe("no reason given.");
  });
});

describe("formatFailureSnackbar", () => {
  it("joins the lead-in and the cause without the final period", () => {
    expect(
      formatFailureSnackbar("Couldn't dismiss the insight", "no reason given."),
    ).toBe("Couldn't dismiss the insight: no reason given");
  });

  it("keeps a period inside the cause", () => {
    expect(
      formatFailureSnackbar("Couldn't rename the chat", "First. Second."),
    ).toBe("Couldn't rename the chat: First. Second");
  });
});

describe("formatActionFailureSnackbar", () => {
  it("keeps the message of the server, without the final period", () => {
    expect(
      formatActionFailureSnackbar(
        "Couldn't dismiss the insight",
        new HttpError("The insight is already dismissed.", 409),
      ),
    ).toBe("Couldn't dismiss the insight: The insight is already dismissed");
    expect(
      formatActionFailureSnackbar(
        "Couldn't dismiss the insight",
        new HttpError("dismiss ins-1 -> 500", 500),
      ),
    ).toBe("Couldn't dismiss the insight: couldn't reach AQuA");
  });
});

describe("formatActionFailure", () => {
  it("keeps a message of the server as the cause, with a final period", () => {
    expect(
      formatActionFailure(
        "Couldn't cancel the investigation",
        new HttpError("Investigation already finished", 409),
      ),
    ).toBe(
      "Couldn't cancel the investigation: Investigation already finished.",
    );
  });

  it("describes a failure that carries only the label of its request", () => {
    expect(
      formatActionFailure(
        "Couldn't save the goal",
        new HttpError("PUT /api/goal -> 502", 502),
      ),
    ).toBe("Couldn't save the goal: couldn't reach AQuA.");
    expect(
      formatActionFailure(
        "Couldn't cancel the investigation",
        new HttpError("cancel b6b1c324 -> empty response", 502),
      ),
    ).toBe("Couldn't cancel the investigation: couldn't reach AQuA.");
  });

  it("describes a request that got no answer, whose status is 0", () => {
    expect(
      formatActionFailure(
        "Couldn't save the goal",
        new HttpError("PUT /api/goal -> 0", 0),
      ),
    ).toBe("Couldn't save the goal: couldn't reach AQuA.");
    expect(
      formatActionFailureSnackbar(
        "Couldn't run the investigation",
        new HttpError("start investigation -> 0", 0),
      ),
    ).toBe("Couldn't run the investigation: couldn't reach AQuA");
  });

  it("does not print the text of the browser for a request that got no answer", () => {
    for (const text of [
      "Failed to fetch",
      "Load failed",
      "NetworkError when attempting to fetch resource.",
    ]) {
      expect(
        formatActionFailure("Couldn't rename the chat", new TypeError(text)),
      ).toBe("Couldn't rename the chat: couldn't reach AQuA.");
    }
    expect(
      formatActionFailureSnackbar(
        "Couldn't rename the chat",
        new TypeError("Failed to fetch"),
      ),
    ).toBe("Couldn't rename the chat: couldn't reach AQuA");
  });

  describe("while the browser is offline", () => {
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    it("keeps a failure that has words for the reader", () => {
      vi.stubGlobal("navigator", { onLine: false });
      expect(
        formatActionFailure(
          "Couldn't attach the file",
          new Error("The file is larger than 10 MB"),
        ),
      ).toBe("Couldn't attach the file: The file is larger than 10 MB.");
      expect(
        formatActionFailureSnackbar(
          "Couldn't attach the file",
          new Error("The file is larger than 10 MB"),
        ),
      ).toBe("Couldn't attach the file: The file is larger than 10 MB");
    });

    it("replaces the text of the browser", () => {
      vi.stubGlobal("navigator", { onLine: false });
      expect(
        formatActionFailure(
          "Couldn't rename the chat",
          new TypeError("Failed to fetch"),
        ),
      ).toBe("Couldn't rename the chat: couldn't reach AQuA.");
    });
  });

  it("keeps a message of the server that has an arrow in it", () => {
    expect(
      formatActionFailure(
        "Couldn't cancel the investigation",
        new HttpError("Cannot move from running -> done", 409),
      ),
    ).toBe(
      "Couldn't cancel the investigation: Cannot move from running -> done.",
    );
  });

  it("says that AQuA did not respond when the client gave up waiting", () => {
    expect(
      formatActionFailure(
        "Couldn't connect to the chat",
        new Error("agent card fetch timed out after 20000ms"),
      ),
    ).toBe("Couldn't connect to the chat: AQuA did not respond in time.");
    expect(
      describeFailure(new Error("agent card fetch timed out after 20000ms"))
        .cause,
    ).toBe("AQuA did not respond in time.");
  });
});

describe("isNotFoundError", () => {
  it("reads HTTP 404 as a missing record, whatever the message", () => {
    expect(
      isNotFoundError(new HttpError("GET /api/x -> 404", 404), "insight"),
    ).toBe(true);
    expect(
      isNotFoundError(new HttpError("GET /api/x -> 502", 502), "insight"),
    ).toBe(false);
  });

  it("reads the sentences of the dashboard routers", () => {
    // `ui/routers/insights.py` and `ui/routers/investigations.py`.
    expect(
      isNotFoundError(
        new Error("No insight with ID ins-9 exists for this agent."),
        "insight",
      ),
    ).toBe(true);
    expect(
      isNotFoundError(
        new Error("No investigation with ID inv-9 exists for this agent."),
        "investigation",
      ),
    ).toBe(true);
    expect(
      isNotFoundError(
        new Error("No trajectory with ID t-9 exists in this investigation."),
        "trajectory",
      ),
    ).toBe(true);
  });

  it("reads the sentences of the agent", () => {
    for (const [message, noun] of [
      ["No insight found with id 'ins-9'.", "insight"],
      ["No investigation found with id 'inv-9'.", "investigation"],
      ["no investigation returned", "investigation"],
      ["No trajectory bundle found for t-9", "trajectory"],
      ["no trajectory returned", "trajectory"],
      ["No record returned", "insight"],
      ["Insight ins-9 not found", "insight"],
      ["Not Found", "trajectory"],
    ] as const) {
      expect(isNotFoundError(new Error(message), noun), message).toBe(true);
    }
  });

  it("matches the sentence of its own noun only", () => {
    expect(
      isNotFoundError(
        new Error("No insight with ID ins-9 exists for this agent."),
        "investigation",
      ),
    ).toBe(false);
  });

  it("leaves every other failure an error", () => {
    expect(
      isNotFoundError(new Error("AQuA returned no insights."), "insight"),
    ).toBe(false);
    expect(isNotFoundError(new Error("notfounded"), "insight")).toBe(false);
    expect(isNotFoundError(new TypeError("Failed to fetch"), "insight")).toBe(
      false,
    );
    // A value that is not an `Error` carries no message to trust.
    expect(isNotFoundError("not found", "insight")).toBe(false);
    expect(isNotFoundError(null, "insight")).toBe(false);
  });
});
