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
import userEvent from "@testing-library/user-event";
import {
  archiveNote,
  formatAtifJsonView,
  TrajectoryContent,
} from "@/src/routes/investigations.$investigationId.trajectories.$trajectoryId";
import type { TrajectoryBundle } from "@/lib/aqua-api";
import {
  CHECKOUT_FIXER_BUNDLE,
  IMAGE_SHA,
} from "@/lib/__fixtures__/atif-checkout-fixer";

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

  it("counts an ATIF bundle's steps, not turns", () => {
    const partial = archiveNote({
      ...CHECKOUT_FIXER_BUNDLE,
      status: "ingested",
      step_count: 8,
      steps_returned: 5,
    });
    expect(partial).toBe(
      "Partial archive: 5 of 8 recorded steps are still stored.",
    );
    expect(archiveNote({ ...CHECKOUT_FIXER_BUNDLE, status: "partial" })).toBe(
      "Some data the document refers to was not read or not stored; the badges below say where.",
    );
    expect(archiveNote({ ...CHECKOUT_FIXER_BUNDLE, status: "truncated" })).toBe(
      "A step exceeded the archive's size cap and was left out.",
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
    expect(note).toContain("The archived copy has expired: 3 steps were");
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

  it("opens an ATIF document on its step view, not as an empty timeline", () => {
    render(<TrajectoryContent bundle={atifBundle} />);

    expect(screen.getByText("ATIF document")).toBeInTheDocument();
    expect(screen.getByTestId("atif-step-view")).toBeInTheDocument();
    expect(screen.getByText("Fix the checkout.")).toBeInTheDocument();
    expect(screen.queryByText(/"Fix the checkout."/)).toBeNull();
    expect(screen.queryByText(/has no turns or tool calls/)).toBeNull();
    expect(screen.queryByText("Timeline replay")).toBeNull();
  });

  it("keeps the raw JSON one click away", async () => {
    render(<TrajectoryContent bundle={atifBundle} />);

    await userEvent.click(screen.getByRole("button", { name: "Raw JSON" }));

    expect(screen.getByText(/"Fix the checkout."/)).toBeInTheDocument();
    expect(screen.queryByTestId("atif-step-view")).toBeNull();
    expect(screen.getByRole("button", { name: "Raw JSON" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
  });

  it("serves stored images through the page's investigation and agent", () => {
    render(
      <TrajectoryContent
        bundle={CHECKOUT_FIXER_BUNDLE}
        investigationId="inv 1"
        agentKey="projects/p/agents/a"
      />,
    );

    const src = screen.getByRole("img").getAttribute("src") ?? "";
    expect(src).toContain(
      `/api/investigations/inv%201/attachments/${IMAGE_SHA}?`,
    );
    expect(src).toContain("trajectory_id=run-42");
    expect(src).toContain(
      `location=${encodeURIComponent("steps[1].message[1]")}`,
    );
  });

  it.each([
    ["attachments an object", { attachments: { a: 1 } }],
    [
      "attachments of the wrong types",
      { attachments: [null, 3, { location: "x", media_type: 5, sha256: 1 }] },
    ],
    ["disabled_checks junk", { disabled_checks: [null, "x", 3] }],
    [
      "a check whose name is not a string",
      {
        disabled_checks: [{ check_id: "c", name: 5, summary: "s" }],
      },
    ],
    [
      "holders of the wrong types",
      {
        disabled_checks: [
          {
            check_id: "c",
            name: "n",
            summary: "s",
            holders: "root",
          },
        ],
      },
    ],
  ])("keeps the step view when the bundle has %s", (_, fields) => {
    render(
      <TrajectoryContent
        bundle={
          { ...CHECKOUT_FIXER_BUNDLE, ...fields } as unknown as TrajectoryBundle
        }
        investigationId="inv-1"
      />,
    );

    expect(screen.getByTestId("atif-step-view")).toBeInTheDocument();
  });

  it("falls back to the raw JSON, with a notice, for a document that is not an object", () => {
    render(
      <TrajectoryContent
        bundle={
          {
            ...atifBundle,
            atif: ["not", "an", "object"],
          } as unknown as TrajectoryBundle
        }
      />,
    );

    expect(screen.getByText(/cannot be shown as steps/)).toBeInTheDocument();
    expect(screen.getByText(/"not"/)).toBeInTheDocument();
  });

  it("links no attachment without an investigation", () => {
    render(<TrajectoryContent bundle={CHECKOUT_FIXER_BUNDLE} />);

    expect(screen.queryByRole("img")).toBeNull();
    expect(
      screen.getAllByText(/Image \(image\/png\), not stored/),
    ).toHaveLength(2);
  });

  it("says so when the ATIF document could not be rebuilt", () => {
    render(<TrajectoryContent bundle={{ ...atifBundle, atif: null }} />);

    expect(
      screen.getByText("The stored document could not be rebuilt."),
    ).toBeInTheDocument();
    expect(screen.queryByText(/has no turns or tool calls/)).toBeNull();
  });

  it("resets view state when remounted under a new route key", async () => {
    const { rerender } = render(
      <TrajectoryContent
        key="agent-a:inv-1:run-42"
        bundle={atifBundle}
        investigationId="inv-1"
        agentKey="agent-a"
      />,
    );

    await userEvent.click(screen.getByRole("button", { name: "Raw JSON" }));
    expect(screen.queryByTestId("atif-step-view")).toBeNull();

    rerender(
      <TrajectoryContent
        key="agent-a:inv-1:run-99"
        bundle={{ ...atifBundle, trajectory_id: "run-99" }}
        investigationId="inv-1"
        agentKey="agent-a"
      />,
    );

    expect(screen.getByTestId("atif-step-view")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Steps" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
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
