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
import { render, screen } from "@testing-library/react";
import {
  archiveNote,
  formatAtifJsonView,
  TrajectoryContent,
} from "@/src/routes/investigations.$investigationId.trajectories.$trajectoryId";
import type { TrajectoryBundle } from "@/lib/aqua-api";

describe("archiveNote", () => {
  it("describes an unarchived trajectory and its investigation", () => {
    const note = archiveNote({
      status: "not_archived",
      step_count: 0,
      steps_returned: 0,
      steps: [],
    } as unknown as TrajectoryBundle);
    expect(note).toContain("This trajectory was never archived.");
    expect(note).toContain("or its investigation could not assemble it.");
  });

  it("describes an expired trajectory archive", () => {
    const note = archiveNote({
      status: "ok",
      step_count: 3,
      steps_returned: 0,
      steps: [],
    } as unknown as TrajectoryBundle);
    expect(note).toContain(
      "The trajectory is gone; this page is what is left of it.",
    );
  });

  it("describes an ATIF bundle whose header was dropped, not as expired", () => {
    for (const status of ["truncated", "partial"] as const) {
      const note = archiveNote({
        status,
        step_count: 3,
        steps_returned: 0,
        steps: [],
        format: "atif",
        atif: null,
      } as unknown as TrajectoryBundle);
      expect(note).toContain("ATIF header exceeded the archive's size cap");
      expect(note).not.toContain("expired");
    }
  });

  it("still describes an ATIF bundle with a header and expired steps as expired", () => {
    const note = archiveNote({
      status: "ingested",
      step_count: 3,
      steps_returned: 0,
      steps: [],
      format: "atif",
      atif: { steps: [] },
    } as unknown as TrajectoryBundle);
    expect(note).toContain("The archived copy has expired");
  });
});

describe("TrajectoryContent", () => {
  const atifBundle: TrajectoryBundle = {
    trajectory_id: "run-42",
    status: "ingested",
    step_count: 2,
    steps_returned: 2,
    steps: [],
    format: "atif",
    atif: {
      schema_version: "ATIF-v1.8",
      trajectory_id: "run-42",
      agent: { name: "checkout-fixer", version: "2.3" },
      steps: [{ step_id: 1, source: "user", message: "Fix the checkout." }],
    },
  };

  it("shows an ATIF document as raw JSON, not as an empty timeline", () => {
    render(<TrajectoryContent bundle={atifBundle} />);

    expect(screen.getByText("ATIF document")).toBeInTheDocument();
    expect(screen.getByText(/"Fix the checkout."/)).toBeInTheDocument();
    expect(screen.queryByText(/has no turns or tool calls/)).toBeNull();
    expect(screen.queryByText("Timeline replay")).toBeNull();
  });

  it("says so when the ATIF document could not be rebuilt", () => {
    render(<TrajectoryContent bundle={{ ...atifBundle, atif: null }} />);

    expect(
      screen.getByText("The stored document could not be rebuilt."),
    ).toBeInTheDocument();
    expect(screen.queryByText(/has no turns or tool calls/)).toBeNull();
  });

  it("cuts a large document and says how large it is", () => {
    const atif = { steps: [{ message: "é".repeat(50) }] };
    const whole = JSON.stringify(atif, null, 2);

    const view = formatAtifJsonView(atif, 20);

    expect(view.text).toBe(whole.slice(0, 20));
    expect(view.truncatedBytes).toBe(new TextEncoder().encode(whole).length);
    expect(formatAtifJsonView(atif).truncatedBytes).toBeNull();
  });
});
