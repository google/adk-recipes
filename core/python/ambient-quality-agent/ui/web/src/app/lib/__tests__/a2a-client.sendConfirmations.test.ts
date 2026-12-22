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

import { beforeEach, describe, expect, it, vi } from "vitest";

const sendMessageStreamMock = vi.fn();

// 1.0 builds clients through a factory rather than `new A2AClient(card)`.
vi.mock("@a2a-js/sdk/client", () => ({
  JsonRpcTransportFactory: class {},
  ClientFactory: class {
    async createFromAgentCard() {
      return { sendMessageStream: sendMessageStreamMock };
    }
  },
}));

// Stub the agent-card fetch the createLhaClient bootstrap requires.
beforeEach(() => {
  sendMessageStreamMock.mockReset();
  global.fetch = vi.fn(
    async () =>
      new Response(
        JSON.stringify({
          name: "lha",
          supportedInterfaces: [
            {
              protocolBinding: "JSONRPC",
              protocolVersion: "1.0",
              url: "http://test/a2a",
              tenant: "",
            },
          ],
          capabilities: { extensions: [] },
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      ),
  ) as unknown as typeof fetch;
});

import { type ConfirmationItem, createLhaClient } from "../a2a-client";
import { dataPartDict } from "../a2a-part";

/**
 * Sends the confirmations on a new client and reads the request back.
 *
 * @param items - The answers to send in one message.
 * @returns The params the SDK client received.
 */
async function sendAndReadParams(items: ConfirmationItem[]) {
  // An empty event stream: the tests inspect only the outgoing params.
  sendMessageStreamMock.mockImplementation(async function* () {});
  const c = await createLhaClient({ contextId: "ctx-test" });
  for await (const _ of c.sendConfirmations(items)) {
    // Draining the iterator runs the body.
  }
  expect(sendMessageStreamMock).toHaveBeenCalledTimes(1);
  return sendMessageStreamMock.mock.calls[0][0];
}

describe("sendConfirmations", () => {
  it("builds for one answer a Message carrying one ADK function_response DataPart", async () => {
    const params = await sendAndReadParams([
      { callId: "adk-conf-1", confirmed: true, payload: { choice: "line" } },
    ]);

    // 1.0 Message has no `kind` discriminator and `role` is a numeric enum
    // (Role.ROLE_USER === 1).
    expect(params.message.role).toBe(1);
    expect(params.message.contextId).toBe("ctx-test");
    // The answer opens a task of its own: it names no task to continue, which
    // `tools/mock_aqa_server.py` relies on.
    expect(params.message.taskId).toBe("");
    expect(params.message.parts).toHaveLength(1);
    const part = params.message.parts[0];
    // ADK's `_parse_tool_confirmation` expects the response dict to be the
    // ToolConfirmation fields directly — not wrapped under a `toolConfirmation`
    // key. See the matching comment in lib/a2a-client.ts.
    expect(dataPartDict(part)).toEqual({
      id: "adk-conf-1",
      name: "adk_request_confirmation",
      response: {
        confirmed: true,
        payload: { choice: "line" },
      },
    });
    // adk_type is PART metadata, not part of the data payload — the backend
    // keys off it to recognise the function response.
    expect(part.metadata).toEqual({ adk_type: "function_response" });
  });

  it("sends confirmed=false with null payload on Decline", async () => {
    const params = await sendAndReadParams([
      { callId: "adk-conf-2", confirmed: false, payload: null },
    ]);

    const part = params.message.parts[0];
    expect((dataPartDict(part) as { response: unknown }).response).toEqual({
      confirmed: false,
      payload: null,
    });
  });

  it("uses the override toolName when provided", async () => {
    const params = await sendAndReadParams([
      {
        callId: "adk-call-clarify-1",
        confirmed: true,
        payload: { choice: "bar" },
        toolName: "clarify",
      },
    ]);

    expect(
      (dataPartDict(params.message.parts[0]) as { name: string }).name,
    ).toBe("clarify");
  });
});
