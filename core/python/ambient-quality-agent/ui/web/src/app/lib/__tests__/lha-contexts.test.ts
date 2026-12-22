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
import { READ_TIMEOUT_MS, ReadTimeoutError } from "../aqua-types";
import { fetchContexts } from "../lha-contexts";

describe("fetchContexts", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const answer = (body: string, status: number): void => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(body, { status })),
    );
  };

  it("keeps the text of the server for a failed read, as every read does", async () => {
    answer("Bad gateway", 502);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "Bad gateway",
      status: 502,
    });

    answer(JSON.stringify({ error: "The store is not reachable" }), 500);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "The store is not reachable",
      status: 500,
    });
  });

  it("keeps a detail message, and does not print the text of the parser", async () => {
    answer(JSON.stringify({ detail: "Internal failure in the store." }), 500);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "Internal failure in the store.",
    });
    // A 200 answer that is not JSON, such as the page of a proxy.
    answer("<html><body>Sign in</body></html>", 200);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "/api/chats -> 200",
      status: 200,
    });
  });

  it("gives up on a read without an answer, as every read does", async () => {
    vi.useFakeTimers();
    try {
      vi.stubGlobal(
        "fetch",
        vi.fn(
          (_url: string, init?: RequestInit) =>
            new Promise<Response>((_resolve, reject) => {
              init?.signal?.addEventListener("abort", () =>
                reject(new DOMException("aborted", "AbortError")),
              );
            }),
        ),
      );
      const read = fetchContexts();
      const settled = expect(read).rejects.toBeInstanceOf(ReadTimeoutError);
      await vi.advanceTimersByTimeAsync(READ_TIMEOUT_MS);
      await settled;
    } finally {
      vi.useRealTimers();
    }
  });

  it("names the request when the answer has no text for a reader", async () => {
    answer("", 502);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "/api/chats -> 502",
    });
    answer("<html><body>Bad gateway</body></html>", 502);
    await expect(fetchContexts()).rejects.toMatchObject({
      message: "/api/chats -> 502",
    });
  });
});
