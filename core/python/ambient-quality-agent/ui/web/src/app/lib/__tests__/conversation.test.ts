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
import type {
  ConversationEvent,
  ConversationPart,
  ConversationTurn,
  TrajectoryBundle,
} from "../aqua-types";
import { timelineOf } from "../conversation";

function event(
  author: string,
  ...parts: ConversationPart[]
): ConversationEvent {
  return {
    author,
    content: { role: author === "user" ? "user" : "model", parts },
  };
}

function trajectory(...turns: ConversationTurn[]): TrajectoryBundle {
  return {
    trajectory_id: "case-1",
    status: "ingested",
    step_count: turns.length,
    steps_returned: turns.length,
    steps: turns,
  };
}

describe("timelineOf", () => {
  it("keeps turns in the order the trajectory had them", () => {
    const items = timelineOf(
      trajectory(
        { turn_index: 0, events: [event("user", { text: "first" })] },
        { turn_index: 1, events: [event("agent", { text: "second" })] },
      ),
    );

    expect(items.map((i) => (i.kind === "text" ? i.text : null))).toEqual([
      "first",
      "second",
    ]);
  });

  it("merges one author's consecutive text into a single bubble", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "part one" }),
          event("agent", { text: "part two" }),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 0,
        author: "agent",
        text: "part one\npart two",
      },
    ]);
  });

  it("breaks the bubble when the author changes inside one turn", () => {
    // An ADK turn holds both sides of the exchange. Merging on turn alone
    // would render the user's prompt and the agent's reply as one bubble
    // attributed to whoever spoke first.
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("user", { text: "ask" }),
          event("agent", { text: "answer" }),
        ],
      }),
    );

    expect(items).toEqual([
      { kind: "text", turnIndex: 0, author: "user", text: "ask" },
      { kind: "text", turnIndex: 0, author: "agent", text: "answer" },
    ]);
  });

  it("places a tool call where it happened, between the text around it", () => {
    // The whole reason the nested shape is served rather than two flat tables:
    // the fork's schema could only put every bubble of a turn before its tools.
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "checking" }),
          event("agent", {
            function_call: { id: "c1", name: "lookup", args: { q: 1 } },
          }),
          event("agent", {
            function_response: {
              id: "c1",
              name: "lookup",
              response: { ok: true },
            },
          }),
          event("agent", { text: "done" }),
        ],
      }),
    );

    expect(items.map((i) => i.kind)).toEqual(["text", "toolGroup", "text"]);
  });

  it("pairs a call with its response and reads the tool's own error", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", {
            function_call: { id: "c1", name: "lookup", args: { q: 1 } },
          }),
          event("agent", {
            function_response: {
              id: "c1",
              name: "lookup",
              response: { error: "nope" },
            },
          }),
        ],
      }),
    );

    expect(items).toHaveLength(1);
    expect(items[0].kind === "toolGroup" && items[0].calls).toEqual([
      {
        callId: "c1",
        turnIndex: 0,
        toolName: "lookup",
        args: { q: 1 },
        response: { error: "nope" },
        isError: true,
        author: "agent",
        eventTime: null,
      },
    ]);
  });

  it("ignores null or empty error fields on successful tool replies and flags explicit failure flags", () => {
    const cases: Array<[Record<string, unknown>, boolean]> = [
      [{ success: true, result: { ok: 1 }, error: null }, false],
      [{ error: "", errors: [] }, false],
      [{ success: false, result: null }, true],
      [{ is_error: true }, true],
      [{ isError: true }, true],
      [{ error_code: "INVALID_ARGUMENT" }, true],
      [{ errors: ["bad input"] }, true],
    ];
    for (const [response, expected] of cases) {
      const items = timelineOf(
        trajectory({
          turn_index: 0,
          events: [
            event("agent", {
              function_call: { id: "c1", name: "lookup", args: {} },
            }),
            event("agent", {
              function_response: { id: "c1", name: "lookup", response },
            }),
          ],
        }),
      );
      expect(
        items[0].kind === "toolGroup" && items[0].calls[0]?.isError,
        JSON.stringify(response),
      ).toBe(expected);
    }
  });

  it("keeps a response whose call was truncated away", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", {
            function_response: {
              id: "c9",
              name: "lookup",
              response: { ok: true },
            },
          }),
        ],
      }),
    );

    expect(
      items[0].kind === "toolGroup" && items[0].calls[0].args,
    ).toBeUndefined();
    expect(items[0].kind === "toolGroup" && items[0].calls[0].toolName).toBe(
      "lookup",
    );
  });

  it("does not mark an empty response on a turn that called a tool", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "" }),
          event("agent", {
            function_call: { id: "c1", name: "lookup", args: {} },
          }),
        ],
      }),
    );

    expect(items.map((i) => i.kind)).toEqual(["toolGroup"]);
  });

  it("marks a model turn with no text and no tool call, instead of dropping it", () => {
    const items = timelineOf(
      trajectory(
        { turn_index: 0, events: [event("user", { text: "do thing" })] },
        { turn_index: 1, events: [event("agent", { text: "" })] },
      ),
    );

    expect(items).toEqual([
      { kind: "text", turnIndex: 0, author: "user", text: "do thing" },
      { kind: "emptyResponse", turnIndex: 1, author: "agent" },
    ]);
  });

  it("marks an empty model reply in the turn that holds the user's prompt", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 2,
        events: [
          event("user", { text: "File the flight." }),
          event("agent", { text: "" }),
        ],
      }),
    );

    expect(items).toEqual([
      { kind: "text", turnIndex: 2, author: "user", text: "File the flight." },
      { kind: "emptyResponse", turnIndex: 2, author: "agent" },
    ]);
  });

  it("attaches a file to the text bubble of the same author", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event(
            "user",
            { text: "Here is the receipt." },
            {
              file_data: {
                file_uri: "gs://jobs/aqa-trajectory-files/a/2026-01-01/ab",
                mime_type: "image/png",
              },
            },
          ),
          event("agent", { text: "Thanks." }),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 0,
        author: "user",
        text: "Here is the receipt.",
        files: [
          {
            mimeType: "image/png",
            uri: "gs://jobs/aqa-trajectory-files/a/2026-01-01/ab",
          },
        ],
      },
      { kind: "text", turnIndex: 0, author: "agent", text: "Thanks." },
    ]);
  });

  it("gives a message that is only a file its own bubble", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "Send the receipt." }),
          event("user", { file_data: { file_uri: "/tmp/f", mime_type: null } }),
        ],
      }),
    );

    expect(items[1]).toEqual({
      kind: "text",
      turnIndex: 0,
      author: "user",
      text: "",
      files: [{ mimeType: null, uri: "/tmp/f" }],
    });
  });

  it("does not mark an empty response on an agent turn that is only a file", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "" }),
          event("agent", {
            file_data: { file_uri: "/tmp/chart", mime_type: "image/png" },
          }),
        ],
      }),
    );

    expect(items.map((i) => i.kind)).toEqual(["text"]);
  });

  it("merges text after a file-only bubble without a leading newline", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("user", {
            file_data: { file_uri: "/tmp/f", mime_type: "application/pdf" },
          }),
          event("user", { text: "What does this say?" }),
        ],
      }),
    );

    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({ text: "What does this say?" });
  });

  it("shows a bubble's files after its text, in the order they came", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event(
            "user",
            { text: "A" },
            { file_data: { file_uri: "/tmp/1", mime_type: "image/png" } },
            { text: "B" },
            { file_data: { file_uri: "/tmp/2", mime_type: "audio/wav" } },
          ),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 0,
        author: "user",
        text: "A\nB",
        files: [
          { mimeType: "image/png", uri: "/tmp/1" },
          { mimeType: "audio/wav", uri: "/tmp/2" },
        ],
      },
    ]);
  });

  it("keeps two files of one message in one bubble", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("user", {
            file_data: { file_uri: "/tmp/1", mime_type: "image/png" },
          }),
          event("user", {
            file_data: { file_uri: "/tmp/2", mime_type: "image/jpeg" },
          }),
        ],
      }),
    );

    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({
      text: "",
      files: [
        { mimeType: "image/png", uri: "/tmp/1" },
        { mimeType: "image/jpeg", uri: "/tmp/2" },
      ],
    });
  });

  it("places a file after the tool calls that came before it", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("agent", { text: "Drawing the chart." }),
          event("agent", {
            function_call: { id: "c1", name: "draw_chart", args: {} },
          }),
          event("agent", {
            function_response: { id: "c1", name: "draw_chart", response: {} },
          }),
          event("agent", {
            file_data: { file_uri: "/tmp/chart", mime_type: "image/png" },
          }),
        ],
      }),
    );

    expect(items.map((i) => i.kind)).toEqual(["text", "toolGroup", "text"]);
    expect(items[2]).toMatchObject({
      text: "",
      files: [{ mimeType: "image/png", uri: "/tmp/chart" }],
    });
  });

  it("keeps the files when text merges into a file-only bubble", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("user", {
            file_data: { file_uri: "/tmp/f", mime_type: "application/pdf" },
          }),
          event("user", { text: "Summarize this." }),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 0,
        author: "user",
        text: "Summarize this.",
        files: [{ mimeType: "application/pdf", uri: "/tmp/f" }],
      },
    ]);
  });

  it("falls back to position when a turn carries no index", () => {
    const items = timelineOf(
      trajectory({ events: [event("user", { text: "hi" })] }),
    );

    expect(items[0]).toEqual({
      kind: "text",
      turnIndex: 0,
      author: "user",
      text: "hi",
    });
  });

  it("records the turn, the author and the time on each item", () => {
    const timed = (
      author: string,
      time: string,
      ...parts: ConversationPart[]
    ): ConversationEvent => ({ ...event(author, ...parts), event_time: time });

    const items = timelineOf(
      trajectory({
        turn_index: 3,
        events: [
          timed("user", "2026-12-01T10:00:00Z", { text: "Book it." }),
          timed("planner", "2026-12-01T10:00:02Z", {
            function_call: { id: "c1", name: "search", args: { q: "x" } },
          }),
          timed("user", "2026-12-01T10:00:05Z", {
            function_response: { id: "c1", name: "search", response: {} },
          }),
          timed("planner", "2026-12-01T10:00:06Z", { text: "Found one." }),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 3,
        author: "user",
        text: "Book it.",
        eventTime: "2026-12-01T10:00:00Z",
      },
      {
        kind: "toolGroup",
        turnIndex: 3,
        author: "planner",
        calls: [
          {
            callId: "c1",
            turnIndex: 3,
            toolName: "search",
            args: { q: "x" },
            response: {},
            isError: false,
            // From the event of the call, not of the response.
            author: "planner",
            eventTime: "2026-12-01T10:00:02Z",
          },
        ],
      },
      {
        kind: "text",
        turnIndex: 3,
        author: "planner",
        text: "Found one.",
        eventTime: "2026-12-01T10:00:06Z",
      },
    ]);
  });

  it("gives a response without a call the author and time of its own event", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          {
            ...event("user", {
              function_response: { id: "lost", name: "search", response: 1 },
            }),
            event_time: "2026-12-01T10:00:05Z",
          },
        ],
      }),
    );

    expect(items).toMatchObject([
      {
        kind: "toolGroup",
        author: "user",
        calls: [{ author: "user", eventTime: "2026-12-01T10:00:05Z" }],
      },
    ]);
  });

  it("ends a run of tool calls when another author calls a tool", () => {
    const call = (id: string): ConversationPart => ({
      function_call: { id, name: "search", args: {} },
    });
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event("planner", call("a"), call("b")),
          event("booker", call("c")),
        ],
      }),
    );

    expect(
      items.map((item) =>
        item.kind === "toolGroup"
          ? [item.author, item.calls.map((c) => c.callId)]
          : null,
      ),
    ).toEqual([
      ["planner", ["a", "b"]],
      ["booker", ["c"]],
    ]);
  });

  it("keeps the model's reasoning apart from its answer", () => {
    const items = timelineOf(
      trajectory({
        turn_index: 0,
        events: [
          event(
            "agent",
            { text: "The policy tool has it.", thought: true },
            { text: "Checking the policy." },
          ),
        ],
      }),
    );

    expect(items).toEqual([
      {
        kind: "text",
        turnIndex: 0,
        author: "agent",
        text: "The policy tool has it.",
        thought: true,
      },
      {
        kind: "text",
        turnIndex: 0,
        author: "agent",
        text: "Checking the policy.",
      },
    ]);
  });
});
