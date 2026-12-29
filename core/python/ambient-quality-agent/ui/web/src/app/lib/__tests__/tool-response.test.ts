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
import { reportsNestedError, unwrapToolPayload } from "../tool-response";

describe("unwrapToolPayload", () => {
  it("returns the document a tool put inside its envelopes", () => {
    const response = {
      success: true,
      result: {
        meta: null,
        content: [{ type: "text", text: '{"cases": [{"id": 7}], "total": 1}' }],
      },
      error: null,
    };
    expect(unwrapToolPayload(response)).toEqual({
      cases: [{ id: 7 }],
      total: 1,
    });
  });

  it("returns the text of a failed call", () => {
    const response = {
      success: true,
      result: {
        content: [{ type: "text", text: "API Error [404]: no such user" }],
        isError: true,
      },
      error: null,
    };
    expect(unwrapToolPayload(response)).toBe("API Error [404]: no such user");
    expect(reportsNestedError(response)).toBe(true);
  });

  it("joins several texts and keeps a text that is no document", () => {
    expect(
      unwrapToolPayload({
        content: [
          { type: "text", text: "first" },
          { type: "text", text: "second" },
        ],
      }),
    ).toBe("first\nsecond");
    expect(unwrapToolPayload("42")).toBe("42");
    expect(unwrapToolPayload("{not json")).toBe("{not json");
  });

  it("leaves a response as it is when a field beside the result says something", () => {
    const withError = { success: false, result: null, error: "timeout" };
    expect(unwrapToolPayload(withError)).toBe(withError);
    const withImage = {
      content: [
        { type: "text", text: "see the chart" },
        { type: "image", data: "…" },
      ],
    };
    expect(unwrapToolPayload(withImage)).toBe(withImage);
    const plain = { hotels: [{ name: "Aster" }], total: 1 };
    expect(unwrapToolPayload(plain)).toBe(plain);
    const withNote = { result: { a: 1 }, warnings: ["slow"] };
    expect(unwrapToolPayload(withNote)).toBe(withNote);
  });
});

describe("reportsNestedError", () => {
  it("reads the flag one level down only", () => {
    expect(reportsNestedError({ result: { is_error: true } })).toBe(true);
    expect(reportsNestedError({ result: { isError: false } })).toBe(false);
    expect(reportsNestedError({ isError: true })).toBe(false);
    expect(reportsNestedError("isError")).toBe(false);
  });
});
