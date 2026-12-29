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
import { atifToTrajectoryDoc } from "../atifToTrajectoryDoc";

function documentWith(
  steps: unknown[],
  extra: Record<string, unknown> = {},
): Record<string, unknown> {
  return {
    schema_version: "ATIF-v1.8",
    trajectory_id: "run-42",
    agent: { name: "checkout-fixer", version: "2.3" },
    steps,
    ...extra,
  };
}

function convertRoot(document: unknown) {
  const doc = atifToTrajectoryDoc(document);
  if (!doc) throw new Error("not converted");
  return doc.root;
}

describe("atifToTrajectoryDoc: tool calls and results", () => {
  const step = {
    step_id: 1,
    source: "agent",
    message: "Reading the files.",
    tool_calls: [
      { tool_call_id: "call_1", function_name: "read_file", arguments: {} },
      { tool_call_id: "call_2", function_name: "run_tests", arguments: {} },
    ],
    observation: {
      results: [
        { source_call_id: "call_1", content: "body { }" },
        { content: "The workspace is read-only." },
        { source_call_id: "call_2", content: "part 1" },
        { source_call_id: "call_2", content: "part 2" },
        { source_call_id: "call_9", content: "names no call" },
      ],
    },
  };

  it("pairs results with calls by id, a call holding every result with its id", () => {
    const [converted] = convertRoot(documentWith([step])).steps;

    expect(converted.toolCalls.map((c) => c.results.length)).toEqual([1, 2]);
    expect(converted.toolCalls[1].results.map((r) => r.content)).toEqual([
      [
        {
          kind: "text",
          name: "content",
          text: "part 1",
          markers: [],
        },
      ],
      [
        {
          kind: "text",
          name: "content",
          text: "part 2",
          markers: [],
        },
      ],
    ]);
  });

  it("keeps a result with no source_call_id on its step, under no call", () => {
    const [converted] = convertRoot(documentWith([step])).steps;

    expect(converted.unpairedResults.map((r) => r.path)).toEqual([
      "steps[0].observation.results[1]",
      "steps[0].observation.results[4]",
    ]);
    expect(converted.unpairedResults[0].sourceCallId).toBeNull();
  });

  it("reads a result on a system step's observation", () => {
    const [converted] = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "system",
          message: "Summary.",
          observation: { results: [{ content: "earlier context" }] },
        },
      ]),
    ).steps;

    expect(converted.unpairedResults).toHaveLength(1);
  });
});

describe("atifToTrajectoryDoc: errors", () => {
  it("reads extra.aqua.error on results, steps and the root", () => {
    const root = convertRoot(
      documentWith(
        [
          {
            step_id: 1,
            source: "agent",
            message: "",
            tool_calls: [
              { tool_call_id: "c", function_name: "run", arguments: {} },
            ],
            observation: {
              results: [
                {
                  source_call_id: "c",
                  content: "2 tests failed",
                  extra: { aqua: { error: { type: "tool_error" } } },
                },
              ],
            },
            extra: {
              aqua: { error: { type: "rate_limited", message: "429" } },
            },
          },
        ],
        { extra: { aqua: { error: { type: null, message: "run aborted" } } } },
      ),
    );

    expect(root.error).toEqual({ type: null, message: "run aborted" });
    expect(root.steps[0].error).toEqual({
      type: "rate_limited",
      message: "429",
    });
    expect(root.steps[0].toolCalls[0].results[0].error).toEqual({
      type: "tool_error",
      message: null,
    });
  });

  it("reads only extra.aqua.error, not the producer's own keys", () => {
    const root = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "agent",
          message: "",
          extra: { error: "boom", aqua: { error: "not an object" } },
        },
      ]),
    );

    expect(root.steps[0].error).toBeNull();
  });
});

describe("atifToTrajectoryDoc: subagents", () => {
  const subagent = (id: string, extra: Record<string, unknown> = {}) => ({
    schema_version: "ATIF-v1.8",
    trajectory_id: id,
    agent: { name: id, version: "1" },
    steps: [{ step_id: 1, source: "agent", message: `${id} works` }],
    ...extra,
  });
  const delegating = (refs: unknown[]) => ({
    step_id: 1,
    source: "agent",
    message: "Delegating.",
    tool_calls: [
      { tool_call_id: "d", function_name: "delegate", arguments: {} },
    ],
    observation: {
      results: [{ source_call_id: "d", subagent_trajectory_ref: refs }],
    },
  });

  it("nests a subagent under the reference that names its trajectory_id", () => {
    const root = convertRoot(
      documentWith([delegating([{ trajectory_id: "css" }])], {
        subagent_trajectories: [subagent("css")],
      }),
    );

    const [ref] = root.steps[0].toolCalls[0].results[0].subagents;
    expect(ref.trajectory?.trajectoryId).toBe("css");
    expect(ref.trajectory?.path).toBe("subagent_trajectories[0]");
    expect(ref.trajectory?.steps[0].message).toEqual([
      {
        kind: "text",
        name: "message",
        text: "css works",
        markers: [],
      },
    ]);
    expect(root.unreferencedSubagents).toEqual([]);
  });

  it("resolves from an enclosing trajectory, as the ingest does", () => {
    const inner = subagent("inner", {
      steps: [delegating([{ trajectory_id: "sibling" }])],
    });
    const root = convertRoot(
      documentWith([delegating([{ trajectory_id: "inner" }])], {
        subagent_trajectories: [inner, subagent("sibling")],
      }),
    );

    const innerView =
      root.steps[0].toolCalls[0].results[0].subagents[0].trajectory;
    const sibling = innerView?.steps[0].toolCalls[0].results[0].subagents[0];
    expect(sibling?.trajectory?.path).toBe("subagent_trajectories[1]");
  });

  it("shows a subagent once and points later references at it", () => {
    const root = convertRoot(
      documentWith(
        [
          delegating([{ trajectory_id: "css" }]),
          { ...delegating([{ trajectory_id: "css" }]), step_id: 2 },
        ],
        { subagent_trajectories: [subagent("css")] },
      ),
    );

    const second = root.steps[1].toolCalls[0].results[0].subagents[0];
    expect(second.trajectory).toBeNull();
    expect(second.shownElsewhere).toBe("css");
  });

  it("does not recurse on a reference back to an enclosing subagent", () => {
    const loop = subagent("loop", {
      steps: [delegating([{ trajectory_id: "loop" }])],
    });
    const root = convertRoot(
      documentWith([delegating([{ trajectory_id: "loop" }])], {
        subagent_trajectories: [loop],
      }),
    );

    const view = root.steps[0].toolCalls[0].results[0].subagents[0].trajectory;
    expect(
      view?.steps[0].toolCalls[0].results[0].subagents[0].shownElsewhere,
    ).toBe("loop");
  });

  it("lists a subagent no reference resolves to, and keeps an unresolved reference", () => {
    const root = convertRoot(
      documentWith(
        [delegating([{ trajectory_id: "gone" }, { session_id: "s" }])],
        {
          subagent_trajectories: [subagent("css")],
        },
      ),
    );

    const refs = root.steps[0].toolCalls[0].results[0].subagents;
    expect(refs.map((r) => [r.trajectory, r.shownElsewhere])).toEqual([
      [null, null],
      [null, null],
    ]);
    expect(refs[1].sessionId).toBe("s");
    expect(root.unreferencedSubagents.map((s) => s.trajectoryId)).toEqual([
      "css",
    ]);
  });
});

describe("atifToTrajectoryDoc: markers", () => {
  const marker = (path: string, reason: string, more = {}) => ({
    path,
    reason,
    ...more,
  });

  it("collects markers at each level", () => {
    const root = convertRoot(
      documentWith(
        [
          {
            step_id: 1,
            source: "agent",
            message: "x",
            tool_calls: [
              {
                tool_call_id: "c",
                function_name: "read_file",
                arguments: {},
                extra: {
                  aqua: { missing: [marker("result", "not_recorded")] },
                },
              },
            ],
            observation: {
              results: [
                {
                  content: [
                    { type: "text", text: "see" },
                    {
                      type: "audio",
                      source: { media_type: "audio/wav", path: "../x.wav" },
                    },
                  ],
                  extra: {
                    aqua: { missing: [marker("content[1]", "path_traversal")] },
                  },
                  subagent_trajectory_ref: [
                    {
                      trajectory_path: "children/lint.json",
                      extra: {
                        aqua: {
                          missing: [
                            marker("trajectory", "read_error", {
                              detail: "404",
                            }),
                          ],
                        },
                      },
                    },
                  ],
                },
              ],
            },
            metrics: {
              prompt_tokens: 1,
              extra: {
                aqua: {
                  missing: [marker("prompt_token_ids", "unsupported_version")],
                },
              },
            },
            extra: {
              aqua: {
                missing: [marker("reasoning_content", "not_recorded")],
              },
            },
          },
        ],
        {
          agent: {
            name: "checkout-fixer",
            version: "2.3",
            extra: {
              aqua: { missing: [marker("new_field", "unsupported_version")] },
            },
          },
          extra: {
            aqua: {
              missing: [marker("agent.tool_definitions", "not_recorded")],
            },
          },
        },
      ),
    );

    expect(root.markers.map((m) => m.path)).toEqual([
      "agent.tool_definitions",
      "agent.new_field",
    ]);
    const [step] = root.steps;
    expect(step.markers).toEqual([
      {
        path: "reasoning_content",
        reason: "not_recorded",
        detail: null,
      },
      {
        path: "metrics.prompt_token_ids",
        reason: "unsupported_version",
        detail: null,
      },
    ]);
    expect(step.toolCalls[0].markers.map((m) => m.path)).toEqual(["result"]);
    const [result] = step.unpairedResults;
    expect(result.markers).toEqual([]);
    expect(result.content[1]).toMatchObject({
      kind: "media",
      partType: "audio",
      markers: [{ path: "content[1]", reason: "path_traversal" }],
    });
    expect(result.subagents[0].markers).toEqual([
      {
        path: "trajectory",
        reason: "read_error",
        detail: "404",
      },
    ]);
  });

  it("skips malformed markers", () => {
    const root = convertRoot(
      documentWith([], {
        extra: {
          aqua: {
            missing: [
              "text",
              { path: 3, reason: "not_recorded" },
              { path: "final_metrics" },
              { path: "final_metrics", reason: "not_recorded", detail: 7 },
            ],
          },
        },
      }),
    );

    expect(root.markers).toEqual([
      {
        path: "final_metrics",
        reason: "not_recorded",
        detail: null,
      },
    ]);
  });
});

describe("atifToTrajectoryDoc: content", () => {
  const userStep = {
    step_id: 1,
    source: "user",
    message: [
      { type: "text", text: "Fix the checkout page." },
      {
        type: "image",
        source: { media_type: "image/png", path: "images/shot.png" },
      },
      {
        type: "image",
        source: { media_type: "image/png", path: "images/receipt.png" },
      },
    ],
    extra: {
      aqua: {
        missing: [{ path: "message[2]", reason: "read_error", detail: "404" }],
      },
    },
  };

  it("reads a message's parts and moves a part's marker to the part", () => {
    const [step] = convertRoot(documentWith([userStep])).steps;

    expect(step.message.map((p) => p.kind)).toEqual(["text", "media", "media"]);
    expect(step.message[2]).toMatchObject({
      partType: "image",
      mediaType: "image/png",
      path: "images/receipt.png",
      location: "steps[0].message[2]",
      markers: [{ path: "message[2]", reason: "read_error", detail: "404" }],
    });
    expect(step.markers).toEqual([]);
  });

  it("keeps a marker on a text part on that part", () => {
    const [step] = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "user",
          message: [{ type: "text", text: "hi" }],
          extra: {
            aqua: {
              missing: [{ path: "message[0]", reason: "invalid_content" }],
            },
          },
        },
      ]),
    ).steps;

    expect(step.message[0]).toMatchObject({
      kind: "text",
      name: "message[0]",
      markers: [{ path: "message[0]", reason: "invalid_content" }],
    });
    expect(step.markers).toEqual([]);
  });

  it("reads context labels and boundaries", () => {
    const steps = convertRoot(
      documentWith([
        { step_id: 1, source: "user", message: "a", is_copied_context: true },
        {
          step_id: 2,
          source: "system",
          message: "summary",
          extra: { context_management: { boundary: "replace" } },
        },
        {
          step_id: 3,
          source: "user",
          message: "b",
          extra: { context_management: { boundary: "replace" } },
        },
      ]),
    ).steps;

    expect(steps.map((s) => [s.isCopiedContext, s.isContextBoundary])).toEqual([
      [true, false],
      [false, true],
      [false, false],
    ]);
  });

  it("writes locations as the ingest's format_json_path does", () => {
    const root = convertRoot(
      documentWith([], {
        subagent_trajectories: [
          {
            trajectory_id: "x",
            agent: { name: "x", version: "1" },
            steps: [
              {
                step_id: 1,
                source: "user",
                message: [
                  {
                    type: "image",
                    source: { media_type: "image/png", path: "a.png" },
                  },
                ],
              },
            ],
          },
        ],
      }),
    );

    const [subagent] = root.unreferencedSubagents;
    expect(subagent.steps[0].message[0]).toMatchObject({
      location: "subagent_trajectories[0].steps[0].message[0]",
    });
  });

  it("reads extra.aqua.message and extra.aqua.content when the native field is empty", () => {
    const [step] = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "user",
          message: "",
          extra: {
            aqua: {
              message: [
                { type: "text", text: "See the invoice." },
                {
                  type: "file",
                  source: {
                    media_type: "application/pdf",
                    path: "files/invoice.pdf",
                  },
                },
              ],
              missing: [
                {
                  path: "extra.aqua.message[1]",
                  reason: "read_error",
                  detail: "404",
                },
              ],
            },
          },
          observation: {
            results: [
              {
                content: [],
                extra: {
                  aqua: {
                    content: [
                      { type: "text", text: "Exported." },
                      {
                        type: "file",
                        source: {
                          media_type: "text/csv",
                          path: "files/out.csv",
                        },
                      },
                    ],
                    missing: [
                      {
                        path: "extra.aqua.content[1]",
                        reason: "path_traversal",
                      },
                    ],
                  },
                },
              },
            ],
          },
        },
      ]),
    ).steps;

    expect(step.message).toEqual([
      {
        kind: "text",
        name: "extra.aqua.message[0]",
        text: "See the invoice.",
        markers: [],
      },
      {
        kind: "media",
        partType: "file",
        mediaType: "application/pdf",
        path: "files/invoice.pdf",
        location: "steps[0].extra.aqua.message[1]",
        markers: [
          {
            path: "extra.aqua.message[1]",
            reason: "read_error",
            detail: "404",
          },
        ],
      },
    ]);
    expect(step.markers).toEqual([]);

    const [result] = step.unpairedResults;
    expect(result.content).toEqual([
      {
        kind: "text",
        name: "extra.aqua.content[0]",
        text: "Exported.",
        markers: [],
      },
      {
        kind: "media",
        partType: "file",
        mediaType: "text/csv",
        path: "files/out.csv",
        location: "steps[0].observation.results[0].extra.aqua.content[1]",
        markers: [
          {
            path: "extra.aqua.content[1]",
            reason: "path_traversal",
            detail: null,
          },
        ],
      },
    ]);
    expect(result.markers).toEqual([]);
  });

  it("keeps non-empty native content instead of reading extra.aqua", () => {
    const [step] = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "user",
          message: "Native text.",
          extra: {
            aqua: {
              message: [{ type: "text", text: "Bridge text." }],
            },
          },
        },
      ]),
    ).steps;

    expect(step.message).toEqual([
      { kind: "text", name: "message", text: "Native text.", markers: [] },
    ]);
  });
});

describe("atifToTrajectoryDoc: malformed and missing fields", () => {
  it("returns null for a value that is not an object", () => {
    expect(atifToTrajectoryDoc(null)).toBeNull();
    expect(atifToTrajectoryDoc([])).toBeNull();
    expect(atifToTrajectoryDoc("{}")).toBeNull();
  });

  it("reads a document with no agent, steps or extra", () => {
    const root = convertRoot({});

    expect(root).toMatchObject({
      path: "",
      trajectoryId: null,
      agentName: null,
      steps: [],
      markers: [],
      error: null,
      unreferencedSubagents: [],
    });
  });

  it("skips values of the wrong shape instead of throwing", () => {
    const root = convertRoot({
      agent: "checkout-fixer",
      extra: { aqua: "not an object" },
      subagent_trajectories: ["x", null],
      steps: [
        "not a step",
        {
          step_id: { nested: true },
          source: 3,
          message: [null, 4, { type: "image" }, { type: "image", source: "x" }],
          tool_calls: "none",
          observation: { results: [null, { subagent_trajectory_ref: ["x"] }] },
          metrics: [1, 2],
          extra: { aqua: { missing: "none" } },
        },
      ],
    });

    const [step] = root.steps;
    expect(step.path).toBe("steps[1]");
    expect(step.stepId).toBe("");
    expect(step.source).toBe("");
    expect(step.message.map((p) => p.kind)).toEqual([
      "unknown",
      "unknown",
      "unknown",
      "unknown",
    ]);
    expect(step.toolCalls).toEqual([]);
    expect(step.unpairedResults).toHaveLength(1);
    expect(step.unpairedResults[0].subagents).toEqual([]);
    expect(step.metrics).toBeNull();
    expect(root.agentName).toBeNull();
  });

  it("keeps metrics without their extra", () => {
    const [step] = convertRoot(
      documentWith([
        {
          step_id: 1,
          source: "agent",
          message: "",
          metrics: { prompt_tokens: 10, extra: { aqua: {} } },
        },
      ]),
    ).steps;

    expect(step.metrics).toEqual({ prompt_tokens: 10 });
  });
});
