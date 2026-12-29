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

import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  forgetConversation,
  listConversations,
  resetConversationsForTest,
} from "../aqua-conversations";
import { mergeContextsWithLocal } from "../lha-contexts";

describe("listConversations", () => {
  const store = new Map<string, string>();
  let original: PropertyDescriptor | undefined;

  beforeEach(() => {
    store.clear();
    original = Object.getOwnPropertyDescriptor(window, "localStorage");
    Object.defineProperty(window, "localStorage", {
      configurable: true,
      value: {
        getItem: (key: string) => store.get(key) ?? null,
        setItem: (key: string, value: string) => {
          store.set(key, value);
        },
      },
    });
    resetConversationsForTest();
  });

  afterEach(() => {
    if (original) Object.defineProperty(window, "localStorage", original);
    else Reflect.deleteProperty(window, "localStorage");
    resetConversationsForTest();
  });

  it("drops a stored record without a time, so that the merge with the chats of the server does not throw", () => {
    store.set(
      "aqua.conversations",
      JSON.stringify([
        { id: "no-time", title: "A chat" },
        { id: "text-time", title: "A chat", lastUpdated: "yesterday" },
        { title: "No ID", lastUpdated: 5 },
        null,
        { id: "old", title: "Old chat", lastUpdated: 1, createdAt: 1 },
        { id: "new", title: "New chat", lastUpdated: 2, createdAt: 2 },
      ]),
    );
    const local = listConversations();
    expect(local.map((c) => c.id)).toEqual(["new", "old"]);
    expect(mergeContextsWithLocal([], local).map((c) => c.context_id)).toEqual([
      "new",
      "old",
    ]);
  });

  it("keeps a stored record whose title is no text, with an empty title", () => {
    store.set(
      "aqua.conversations",
      JSON.stringify([
        { id: "no-title", lastUpdated: 5, createdAt: 5 },
        { id: "number-title", title: 7, lastUpdated: 4, createdAt: 4 },
        { id: "titled", title: "A chat", lastUpdated: 3, createdAt: 3 },
      ]),
    );
    const local = listConversations();
    expect(local.map((c) => [c.id, c.title])).toEqual([
      ["no-title", ""],
      ["number-title", ""],
      ["titled", "A chat"],
    ]);
    expect(mergeContextsWithLocal([], local).map((c) => c.context_id)).toEqual([
      "no-title",
      "number-title",
      "titled",
    ]);
    // A later write keeps the record in the storage.
    forgetConversation("titled");
    expect(listConversations().map((c) => c.id)).toEqual([
      "no-title",
      "number-title",
    ]);
  });
});
