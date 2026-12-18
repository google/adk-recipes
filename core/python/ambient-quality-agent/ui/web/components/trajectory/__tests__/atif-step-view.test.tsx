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
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { AtifStepView, STEP_PAGE_SIZE } from "../atif/step-view";
import { describeMarker } from "../atif/badges";
import { readHttpUrl } from "../atif/parts";
import { SHORT_TEXT_LIMIT } from "../atif/text";
import type { AtifDisabledCheck, TrajectoryAttachment } from "@/lib/aqua-api";
import { atifToTrajectoryDoc } from "@/lib/trajectory/atifToTrajectoryDoc";
import {
  CHECKOUT_FIXER_ATIF,
  CHECKOUT_FIXER_BUNDLE,
  IMAGE_SHA,
} from "@/lib/__fixtures__/atif-checkout-fixer";

const buildUrl = (sha256: string, location: string) =>
  `/att/${sha256}?location=${encodeURIComponent(location)}`;

function renderView(
  atif: Record<string, unknown> = CHECKOUT_FIXER_ATIF,
  {
    checks = CHECKOUT_FIXER_BUNDLE.disabled_checks ?? [],
    attachments = CHECKOUT_FIXER_BUNDLE.attachments ?? [],
  }: {
    checks?: AtifDisabledCheck[];
    attachments?: TrajectoryAttachment[];
  } = {},
) {
  const doc = atifToTrajectoryDoc(atif);
  if (!doc) throw new Error("not converted");
  return render(
    <AtifStepView
      doc={doc}
      disabledChecks={checks}
      attachments={attachments}
      buildAttachmentUrl={buildUrl}
    />,
  );
}

function stepCard(stepId: number): HTMLElement {
  return screen.getAllByRole("article", { name: `Step ${stepId}` })[0];
}

function oneStep(step: Record<string, unknown>): Record<string, unknown> {
  return {
    schema_version: "ATIF-v1.8",
    agent: { name: "a", version: "1" },
    steps: [{ step_id: 1, source: "agent", message: "", ...step }],
  };
}

function buildCheck(checkId: string, holders: string[]): AtifDisabledCheck {
  return {
    check_id: checkId,
    name: `${checkId} check`,
    summary: `${checkId} not recorded`,
    holders,
  };
}

describe("AtifStepView: the step view", () => {
  it("shows each step's source, text, reasoning, tool calls, results and metrics", () => {
    renderView();

    const step = stepCard(3);
    expect(within(step).getAllByText("Agent")[0]).toBeInTheDocument();
    expect(within(step).getByText("Reading the files.")).toBeInTheDocument();
    expect(
      within(step).getByText(/The button color comes from a\.css/),
    ).toBeInTheDocument();
    const calls = within(step).getAllByTestId("atif-tool-call");
    expect(
      calls.map((c) => within(c).getAllByText(/./)[0].textContent),
    ).toEqual([
      "read_file",
      "read_file",
      "delegate",
      "record_screen",
      "lint_css",
    ]);
    // A call with two results shows both.
    expect(within(calls[0]).getAllByTestId("atif-result")).toHaveLength(2);
    expect(
      within(calls[1]).getByText("No result recorded."),
    ).toBeInTheDocument();
    expect(
      within(step).getByText("Results with no tool call"),
    ).toBeInTheDocument();
    // The nested subagent's metrics come first; the step's are last.
    const metrics = within(step)
      .getAllByLabelText("Metrics")
      .at(-1) as HTMLElement;
    expect(within(metrics).getByText("prompt_tokens")).toBeInTheDocument();
    expect(
      within(metrics).getByText((1840).toLocaleString()),
    ).toBeInTheDocument();
  });

  it("nests a subagent embedded from its file and says when one is not in the document", () => {
    renderView();

    const subagents = screen.getAllByTestId("atif-subagent");
    expect(
      within(subagents[0]).getByText(/The selector `\.checkout button`/),
    ).toBeInTheDocument();
    expect(
      within(subagents[0]).getAllByText("children/css-checker.atif.json")[0],
    ).toBeInTheDocument();
    expect(
      within(subagents[1]).getByText("The subagent is not in the document."),
    ).toBeInTheDocument();
  });
});

describe("AtifStepView: a marker on the root", () => {
  it("names only the checks switched off for the root in its banner", () => {
    renderView();

    const banner = screen.getByRole("region", {
      name: "Some review checks were not run on this trajectory",
    });
    const items = within(banner)
      .getAllByRole("listitem")
      .map((li) => li.textContent);
    expect(items).toContain(
      "Dropped-content check not run: content dropped by the converter.",
    );
    expect(items).toContain(
      "Unlisted-tool check not run: tool definitions not recorded.",
    );
    expect(banner).not.toHaveTextContent("Media check not run");
    expect(banner).not.toHaveTextContent("Failed-call check not run");
    expect(
      within(banner)
        .getAllByTestId("marker-badge")
        .map((badge) => badge.textContent),
    ).toEqual([
      "steps[].message: dropped by the converter",
      "agent.tool_definitions: not recorded",
    ]);
    expect(within(banner).getByTestId("item-checks")).toHaveTextContent(
      "Not run for single items or subagents: media check, failed-call check, subagent check; the badges below say where.",
    );
  });

  it("names a check switched off on the root with its summary", () => {
    renderView(
      {
        ...oneStep({}),
        extra: {
          aqua: {
            missing: [{ path: "steps[].timestamp", reason: "not_recorded" }],
          },
        },
      },
      { checks: [buildCheck("timing", [""])] },
    );

    expect(screen.getByRole("region")).toHaveTextContent(
      "Timing check not run: timing not recorded.",
    );
  });

  it("gives a subagent its own banner for its root's checks", () => {
    renderView(
      {
        ...oneStep({
          observation: {
            results: [{ subagent_trajectory_ref: [{ trajectory_id: "sub" }] }],
          },
        }),
        subagent_trajectories: [
          {
            trajectory_id: "sub",
            agent: { name: "sub", version: "1" },
            steps: [{ step_id: 1, source: "agent", message: "x" }],
            extra: {
              aqua: {
                missing: [{ path: "system_prompt", reason: "not_recorded" }],
              },
            },
          },
        ],
      },
      {
        checks: [buildCheck("instructions", ["subagent_trajectories[0]"])],
      },
    );

    expect(
      screen.queryByRole("region", { name: /on this trajectory/ }),
    ).toBeNull();
    expect(
      screen.getByRole("region", {
        name: "Some review checks were not run on this subagent",
      }),
    ).toHaveTextContent("Instructions check not run");
    expect(screen.getByTestId("item-checks")).toHaveTextContent(
      "instructions check",
    );
  });

  it("shows no banner for a document with no marker and no check", () => {
    renderView(oneStep({}), { checks: [] });

    expect(screen.queryByRole("region")).toBeNull();
  });
});

describe("AtifStepView: a marker on a step, call, result, part or reference", () => {
  it("shows a badge with its reason on each", () => {
    renderView();

    expect(within(stepCard(2)).getByTestId("marker-badge")).toHaveTextContent(
      "message[2]: could not be read (404)",
    );
    const step3 = stepCard(3);
    const calls = within(step3).getAllByTestId("atif-tool-call");
    expect(within(calls[1]).getByTestId("marker-badge")).toHaveTextContent(
      "result: not recorded",
    );
    expect(within(calls[3]).getByTestId("marker-badge")).toHaveTextContent(
      "content[1]: outside the prefix",
    );
    const [, unresolved] = screen.getAllByTestId("atif-subagent");
    expect(within(unresolved).getByTestId("marker-badge")).toHaveTextContent(
      "trajectory: could not be read (404)",
    );
  });

  it("shows a marker on a text part on that part", () => {
    renderView(
      oneStep({
        source: "user",
        message: [
          { type: "text", text: "Fix the checkout page." },
          { type: "text", text: "Thanks." },
        ],
        extra: {
          aqua: {
            missing: [
              {
                path: "message[0]",
                reason: "unsupported_type",
                detail: "x",
              },
            ],
          },
        },
        observation: {
          results: [
            {
              content: [{ type: "text", text: "tool says" }],
              extra: {
                aqua: {
                  missing: [{ path: "content[0]", reason: "invalid_content" }],
                },
              },
            },
          ],
        },
      }),
      { checks: [] },
    );

    const part = screen.getByTestId("text-part-message[0]");
    expect(part).toHaveTextContent("Fix the checkout page.");
    expect(within(part).getByTestId("marker-badge")).toHaveTextContent(
      "message[0]: dropped by the converter (x)",
    );
    expect(
      within(screen.getByTestId("text-part-message[1]")).queryByTestId(
        "marker-badge",
      ),
    ).toBeNull();
    expect(
      within(screen.getByTestId("text-part-content[0]")).getByTestId(
        "marker-badge",
      ),
    ).toHaveTextContent("content[0]: invalid content");
  });

  it("describes a marker by its path, its reason in words and its detail", () => {
    expect(
      describeMarker({ path: "result", reason: "not_recorded", detail: null }),
    ).toBe("result: not recorded");
    expect(
      describeMarker({ path: "trajectory", reason: "too_large", detail: "8" }),
    ).toBe("trajectory: over a limit (8)");
  });

  it("shows an unknown reason as written", () => {
    expect(
      describeMarker({ path: "x", reason: "new_reason", detail: null }),
    ).toBe("x: new_reason");
  });
});

describe("AtifStepView: extra.aqua.error", () => {
  it("shows a failed badge for each tool-error convention and on the step", () => {
    renderView();

    const calls = within(stepCard(3)).getAllByTestId("atif-tool-call");
    expect(within(calls[3]).getByTestId("failed-badge")).toHaveTextContent(
      "Tool call failed: tool_error: the recorder stopped early",
    );
    expect(within(calls[4]).getByTestId("failed-badge")).toHaveTextContent(
      "Tool call failed",
    );
    expect(within(stepCard(4)).getByTestId("failed-badge")).toHaveTextContent(
      "Tool call failed",
    );
    expect(within(stepCard(7)).getByTestId("failed-badge")).toHaveTextContent(
      "Step failed: rate_limited: HTTP 429",
    );
  });

  it("shows a failed badge on the trajectory", () => {
    renderView(
      {
        ...oneStep({}),
        extra: { aqua: { error: { type: null, message: "run aborted" } } },
      },
      { checks: [] },
    );

    const badges = screen.getAllByTestId("failed-badge");
    expect(badges.map((b) => b.textContent)).toEqual([
      "Trajectory failed: run aborted",
    ]);
  });
});

describe("AtifStepView: copied context and context boundaries", () => {
  it("labels a copied-context step and draws a divider at the boundary", () => {
    renderView();

    expect(within(stepCard(6)).getByText("Copied context")).toBeInTheDocument();
    expect(within(stepCard(3)).queryByText("Copied context")).toBeNull();
    const dividers = screen.getAllByTestId("context-boundary");
    expect(dividers).toHaveLength(1);
    expect(dividers[0]).toHaveTextContent(
      "Context boundary: the agent's context starts again here",
    );
    expect(dividers[0].nextElementSibling).toBe(stepCard(5));
  });
});

describe("AtifStepView: a stored image", () => {
  it("loads lazily through the attachment route and opens in the lightbox", async () => {
    renderView();

    const image = within(stepCard(2)).getByRole("img");
    expect(image).toHaveAttribute(
      "src",
      buildUrl(IMAGE_SHA, "steps[1].message[1]"),
    );
    expect(image).toHaveAttribute("loading", "lazy");
    expect(image).toHaveAttribute(
      "alt",
      "Image from the trajectory: images/shot.png",
    );

    await userEvent.click(
      screen.getByRole("button", {
        name: "Open the image from the trajectory: images/shot.png",
      }),
    );
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("img")).toHaveAttribute(
      "src",
      buildUrl(IMAGE_SHA, "steps[1].message[1]"),
    );
  });

  it("offers a stored image the route does not serve inline as a download", () => {
    renderView(
      oneStep({
        source: "user",
        message: [
          {
            type: "image",
            source: { media_type: "image/svg+xml", path: "a.svg" },
          },
        ],
      }),
      {
        checks: [],
        attachments: [
          {
            location: "steps[0].message[0]",
            uri: "u",
            media_type: "image/svg+xml",
            sha256: IMAGE_SHA,
            size_bytes: 10,
          },
        ],
      },
    );

    expect(screen.queryByRole("img")).toBeNull();
    expect(
      screen.getByRole("link", { name: /Download image/ }),
    ).toHaveAttribute("href", buildUrl(IMAGE_SHA, "steps[0].message[0]"));
  });
});

describe("AtifStepView: an http(s) image, an audio part", () => {
  it("shows an https image as a link that is never loaded", () => {
    renderView();

    const link = within(stepCard(2)).getByRole("link", {
      name: /https:\/\/example\.com\/checkout-mockup\.png/,
    });
    expect(link).toHaveAttribute(
      "href",
      "https://example.com/checkout-mockup.png",
    );
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
    expect(
      within(stepCard(2))
        .getAllByRole("img")
        .map((i) => i.getAttribute("src")),
    ).not.toContain("https://example.com/checkout-mockup.png");
  });

  it("shows a stored audio part as a link through the attachment route", () => {
    renderView(
      oneStep({
        source: "user",
        message: [
          { type: "audio", source: { media_type: "audio/wav", path: "a.wav" } },
        ],
      }),
      {
        checks: [],
        attachments: [
          {
            location: "steps[0].message[0]",
            uri: "u",
            media_type: "audio/wav",
            sha256: IMAGE_SHA,
            size_bytes: 10,
          },
        ],
      },
    );

    expect(
      screen.getByRole("link", { name: /Download audio/ }),
    ).toHaveAttribute("href", buildUrl(IMAGE_SHA, "steps[0].message[0]"));
    expect(screen.queryByRole("img")).toBeNull();
    expect(
      document.querySelector("audio, video, iframe, object, embed"),
    ).toBeNull();
  });

  it("shows an http audio part as a link and an unread image as text", () => {
    renderView();

    expect(
      within(stepCard(2)).getByText(/Image \(image\/png\), not stored/),
    ).toBeInTheDocument();
    renderView(
      oneStep({
        source: "user",
        message: [
          {
            type: "audio",
            source: {
              media_type: "audio/wav",
              path: "http://example.com/a.wav",
            },
          },
        ],
      }),
      { checks: [] },
    );
    expect(
      screen.getByRole("link", { name: /http:\/\/example\.com\/a\.wav/ }),
    ).toHaveAttribute("href", "http://example.com/a.wav");
  });

  it("renders text and file parts from extra.aqua bridge fields", () => {
    renderView(
      oneStep({
        source: "user",
        message: "",
        extra: {
          aqua: {
            message: [
              { type: "text", text: "See the attached invoice." },
              {
                type: "file",
                source: {
                  media_type: "application/pdf",
                  path: "files/invoice.pdf",
                },
              },
            ],
          },
        },
        observation: {
          results: [
            {
              extra: {
                aqua: {
                  content: [
                    {
                      type: "file",
                      source: {
                        media_type: "text/csv",
                        path: "files/missing.csv",
                      },
                    },
                  ],
                  missing: [
                    {
                      path: "extra.aqua.content[0]",
                      reason: "read_error",
                      detail: "404",
                    },
                  ],
                },
              },
            },
          ],
        },
      }),
      {
        checks: [],
        attachments: [
          {
            location: "steps[0].extra.aqua.message[1]",
            uri: "u",
            media_type: "application/pdf",
            sha256: IMAGE_SHA,
            size_bytes: 2048,
          },
        ],
      },
    );

    expect(screen.getByText("See the attached invoice.")).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: /Download file \(application\/pdf/ }),
    ).toHaveAttribute(
      "href",
      buildUrl(IMAGE_SHA, "steps[0].extra.aqua.message[1]"),
    );
    expect(
      screen.getByText(/File \(text\/csv\), not stored/),
    ).toBeInTheDocument();
    expect(screen.getByTestId("marker-badge")).toHaveTextContent(
      "extra.aqua.content[0]: could not be read (404)",
    );
  });
});

describe("AtifStepView: untrusted content", () => {
  it("renders markup and markdown in the document as text", () => {
    const { container } = renderView(
      oneStep({
        message:
          '<img src="x" onerror="alert(1)"> ![x](https://evil.example/x.png)',
        tool_calls: [
          {
            tool_call_id: "c",
            function_name: "<b>tool</b>",
            arguments: { html: "<script>alert(1)</script>" },
          },
        ],
      }),
      { checks: [] },
    );

    expect(container.querySelector("img, script, b")).toBeNull();
    expect(
      screen.getByText(/<img src="x" onerror="alert\(1\)">/),
    ).toBeInTheDocument();
    expect(screen.getByText("<b>tool</b>")).toBeInTheDocument();
  });

  it("links only http and https URLs", () => {
    expect(readHttpUrl("javascript:alert(1)")).toBeNull();
    expect(readHttpUrl("data:image/png;base64,AAAA")).toBeNull();
    expect(readHttpUrl("file:///etc/passwd")).toBeNull();
    expect(readHttpUrl("images/shot.png")).toBeNull();
    expect(readHttpUrl("https://example.com/a.png")).toBe(
      "https://example.com/a.png",
    );

    renderView(
      oneStep({
        source: "user",
        message: [
          {
            type: "image",
            source: { media_type: "image/png", path: "javascript:alert(1)" },
          },
          {
            type: "image",
            source: {
              media_type: "image/png",
              path: "data:image/png;base64,AAAA",
            },
          },
        ],
      }),
      { checks: [] },
    );
    expect(screen.queryByRole("link")).toBeNull();
    expect(screen.queryByRole("img")).toBeNull();
  });

  it("cuts every short field taken from the document", async () => {
    const huge = "z".repeat(1_000_000);
    const { container } = renderView(
      {
        schema_version: huge,
        trajectory_id: huge,
        agent: { name: huge, version: huge, model_name: huge },
        steps: [
          {
            step_id: huge,
            source: huge,
            timestamp: huge,
            model_name: huge,
            message: "",
            tool_calls: [
              { tool_call_id: huge, function_name: huge, arguments: {} },
            ],
            metrics: { [huge]: huge },
            extra: {
              aqua: {
                missing: [{ path: huge, reason: huge, detail: huge }],
                error: { type: huge, message: huge },
              },
            },
          },
        ],
      },
      { checks: [] },
    );

    expect(container.textContent?.length ?? 0).toBeLessThan(
      40 * (SHORT_TEXT_LIMIT + 40),
    );
    const [first] = screen.getAllByRole("button", {
      name: "Show all 1,000,000 characters",
    });
    await userEvent.click(first);
    expect(container.textContent?.length ?? 0).toBeGreaterThan(1_000_000);
  });
});

describe("AtifStepView: large documents", () => {
  it("renders a page of steps and adds the next page on request", async () => {
    const total = STEP_PAGE_SIZE * 2 + 50;
    renderView(
      {
        schema_version: "ATIF-v1.8",
        agent: { name: "a", version: "1" },
        steps: Array.from({ length: total }, (_, i) => ({
          step_id: i + 1,
          source: "agent",
          message: `step ${i + 1}`,
        })),
      },
      { checks: [] },
    );

    expect(screen.getAllByTestId("atif-step")).toHaveLength(STEP_PAGE_SIZE);
    const more = screen.getByRole("button", {
      name: `Show ${STEP_PAGE_SIZE} more steps (${(total - STEP_PAGE_SIZE).toLocaleString()} not shown)`,
    });
    more.focus();
    await userEvent.keyboard("{Enter}");
    expect(screen.getAllByTestId("atif-step")).toHaveLength(STEP_PAGE_SIZE * 2);
    await userEvent.click(
      screen.getByRole("button", { name: /Show 50 more steps/ }),
    );
    expect(screen.getAllByTestId("atif-step")).toHaveLength(total);
    expect(screen.queryByRole("button", { name: /more steps/ })).toBeNull();
  });

  it("bounds the page across subagents, and renders a collapsed subagent only once opened", async () => {
    // The review's sizes: a root of 5,000 steps whose first step leads into
    // 80 nested subagents of 50 steps each.
    const nest = (level: number): Record<string, unknown> => ({
      trajectory_id: `sub-${level}`,
      agent: { name: `sub-${level}`, version: "1" },
      steps: Array.from({ length: 50 }, (_, i) => ({
        step_id: i + 1,
        source: "agent",
        message: `sub-${level} step ${i + 1}`,
        ...(i === 0 && level < 80
          ? {
              observation: {
                results: [
                  {
                    subagent_trajectory_ref: [
                      { trajectory_id: `sub-${level + 1}` },
                    ],
                  },
                ],
              },
            }
          : {}),
      })),
      ...(level < 80 ? { subagent_trajectories: [nest(level + 1)] } : {}),
    });
    const root = {
      schema_version: "ATIF-v1.8",
      agent: { name: "root", version: "1" },
      steps: Array.from({ length: 5000 }, (_, i) => ({
        step_id: i + 1,
        source: "agent",
        message: `root step ${i + 1}`,
        ...(i === 0
          ? {
              observation: {
                results: [
                  { subagent_trajectory_ref: [{ trajectory_id: "sub-1" }] },
                ],
              },
            }
          : {}),
      })),
      subagent_trajectories: [nest(1)],
    };

    renderView(root, { checks: [] });

    expect(screen.getAllByTestId("atif-step")).toHaveLength(STEP_PAGE_SIZE);
    // sub-1 and sub-2 start open; sub-3 is collapsed and renders no step.
    expect(screen.queryByText("sub-3 step 1")).toBeNull();
    const collapsed = screen
      .getAllByTestId("subagent-disclosure")
      .filter((d) => !(d as HTMLDetailsElement).open);
    expect(collapsed).toHaveLength(1);
    // Nothing but its summary: no header, banner or step list.
    expect(Array.from(collapsed[0].children).map((c) => c.tagName)).toEqual([
      "SUMMARY",
    ]);

    await userEvent.click(within(collapsed[0]).getByText("50 steps"));
    expect(await screen.findByText("sub-3 step 1")).toBeInTheDocument();
    expect(screen.getAllByTestId("atif-step")).toHaveLength(STEP_PAGE_SIZE);
  });

  it("counts hidden steps of open subagents nested past the page budget", async () => {
    const extraRoot = 5;
    const subSteps = 7;
    const hiddenTotal = extraRoot + subSteps;
    renderView(
      {
        schema_version: "ATIF-v1.8",
        agent: { name: "root", version: "1" },
        steps: Array.from({ length: STEP_PAGE_SIZE + extraRoot }, (_, i) => ({
          step_id: i + 1,
          source: "agent",
          message: `root step ${i + 1}`,
          ...(i === STEP_PAGE_SIZE + extraRoot - 1
            ? {
                observation: {
                  results: [
                    { subagent_trajectory_ref: [{ trajectory_id: "late" }] },
                  ],
                },
              }
            : {}),
        })),
        subagent_trajectories: [
          {
            trajectory_id: "late",
            agent: { name: "late", version: "1" },
            steps: Array.from({ length: subSteps }, (_, i) => ({
              step_id: i + 1,
              source: "agent",
              message: `late step ${i + 1}`,
            })),
          },
        ],
      },
      { checks: [] },
    );

    expect(screen.getAllByTestId("atif-step")).toHaveLength(STEP_PAGE_SIZE);
    const more = screen.getByRole("button", {
      name: `Show ${hiddenTotal} more steps (${hiddenTotal} not shown)`,
    });
    await userEvent.click(more);
    expect(screen.getAllByTestId("atif-step")).toHaveLength(
      STEP_PAGE_SIZE + hiddenTotal,
    );
    expect(screen.queryByRole("button", { name: /more steps/ })).toBeNull();
  });

  it("cuts a very long text and shows the rest on request", async () => {
    renderView(oneStep({ message: "x".repeat(30_000) }), { checks: [] });

    await userEvent.click(
      screen.getByRole("button", { name: "Show all 30,000 characters" }),
    );
    expect(screen.getByText("x".repeat(30_000))).toBeInTheDocument();
  });

  it("clips overlong check names and summaries in ChecksBanner", () => {
    const longName = `check-${"a".repeat(250)}`;
    const longSummary = `summary-${"b".repeat(250)}`;
    const longOtherName = `other-${"c".repeat(250)}`;
    renderView(oneStep({}), {
      checks: [
        {
          check_id: "root_check",
          name: longName,
          summary: longSummary,
          holders: [""],
        },
        {
          check_id: "item_check",
          name: longOtherName,
          summary: "item summary",
          holders: ["steps[0]"],
        },
      ],
    });

    const showButtons = screen.getAllByRole("button", { name: /^Show all / });
    expect(showButtons).toHaveLength(3);
  });
});
