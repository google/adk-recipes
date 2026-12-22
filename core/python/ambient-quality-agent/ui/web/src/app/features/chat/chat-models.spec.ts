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
import type { ChatMessage } from "../../lib/chat-types";
import {
  buildSafeFileImageSrc,
  countRecordedRootCauses,
  describeChatFailureCause,
  formatRootCausePreview,
  formatTooLargeFailure,
} from "./chat-models";

describe("countRecordedRootCauses", () => {
  const buildMessage = (name: string, result: unknown): ChatMessage => ({
    id: "m1",
    role: "assistant",
    createdAt: 0,
    segments: [{ kind: "tool", callId: "c1", name, args: null, result }],
  });

  it("counts only the record_root_cause calls that answered that they recorded", () => {
    expect(countRecordedRootCauses([])).toBe(0);
    expect(
      countRecordedRootCauses([
        buildMessage("record_root_cause", { recorded: true }),
        // A rejected diagnosis, a call without an answer and another tool
        // record nothing.
        buildMessage("record_root_cause", { recorded: false }),
        buildMessage("record_root_cause", undefined),
        buildMessage("get_insight", { recorded: true }),
        buildMessage("record_root_cause", { recorded: true }),
      ]),
    ).toBe(2);
  });
});

describe("describeChatFailureCause", () => {
  it("names the message of an error answer, also from inside a stream", () => {
    // An error answer with a code of the protocol is a typed error.
    const typed = Object.assign(new Error("Task not found"), {
      envelopeCode: -32001,
    });
    expect(describeChatFailureCause(typed)).toBe("Task not found.");
    // Inside a stream it is the cause of the error that names the stream.
    const framed = new Error(
      "SSE event contained an error: Model quota exceeded (Code: -32603) Data: {}",
      {
        cause: Object.assign(new Error("Model quota exceeded"), {
          envelopeCode: -32603,
        }),
      },
    );
    expect(describeChatFailureCause(framed)).toBe("Model quota exceeded.");
  });

  it("says that AQuA was not reached for a failure without a message of the server", () => {
    expect(describeChatFailureCause(new TypeError("fetch failed"))).toBe(
      "couldn't reach AQuA.",
    );
    expect(
      describeChatFailureCause(
        new Error("stream cut", { cause: new TypeError("terminated") }),
      ),
    ).toBe("couldn't reach AQuA.");
    // An error answer without a message carries the sentence of the client
    // library, which is not a text of the server.
    const bare = Object.assign(new Error("An unexpected error occurred."), {
      envelopeCode: -32603,
    });
    expect(describeChatFailureCause(bare)).toBe("couldn't reach AQuA.");
  });
});

describe("formatRootCausePreview", () => {
  it("groups its counts as the body of the panel does", () => {
    const edits = Array.from({ length: 1000 }, (_, i) => ({
      path: `app/f${i}.py`,
    }));
    expect(formatRootCausePreview({ edits })).toBe(
      "1,000 changes · 1,000 files",
    );
    expect(formatRootCausePreview({ edits: [{ path: "a.py" }] })).toBe(
      "1 change · a.py",
    );
    expect(formatRootCausePreview({ edits: [] })).toBe("0 changes");
  });
});

describe("formatTooLargeFailure", () => {
  const refuse = (error: string | null): Error =>
    Object.assign(new Error("An unexpected error occurred."), {
      name: "JsonRpcTransportError",
      status: 413,
      ...(error === null ? {} : { errorResponse: { error } }),
    });
  const sentence = (limit: string): string =>
    `Couldn't send the message: it is over the size limit${limit}. Shorten it or remove a file, then send it again.`;

  it("names the limit of the server in the form of the app", () => {
    expect(
      formatTooLargeFailure(
        refuse("Request body too large (limit is 10 MiB)."),
      ),
    ).toBe(sentence(" of 10 MB"));
    // A limit with a decimal keeps it.
    expect(
      formatTooLargeFailure(
        refuse("Request body too large (limit is 2.5 MiB)."),
      ),
    ).toBe(sentence(" of 2.5 MB"));
    expect(
      formatTooLargeFailure(
        refuse("Request body too large (limit is 524288 bytes)."),
      ),
    ).toBe(sentence(" of 512.0 KB"));
  });

  it("names no limit when the answer has none", () => {
    expect(formatTooLargeFailure(refuse("Payload too large"))).toBe(
      sentence(""),
    );
    expect(formatTooLargeFailure(refuse(null))).toBe(sentence(""));
  });
});

describe("buildSafeFileImageSrc", () => {
  it("keeps a same-origin path and inline bytes of an image", () => {
    expect(
      buildSafeFileImageSrc({
        uri: "/api/artifacts/a.png",
        mimeType: "image/png",
      }),
    ).toBe("/api/artifacts/a.png");
    expect(
      buildSafeFileImageSrc({ bytes: "QUJD", mimeType: "image/png" }),
    ).toBe("data:image/png;base64,QUJD");
  });

  it("refuses a path that a browser reads as another host", () => {
    for (const uri of [
      "/\\evil.example/p.png",
      "//evil.example/p.png",
      "/v2//evil.example/p.png",
      "https://evil.example/p.png",
    ]) {
      expect(buildSafeFileImageSrc({ uri, mimeType: "image/png" })).toBeNull();
    }
  });
});
