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

/** What a tool answered, without the envelope its framework put around it.
 *
 * A tool of an agent framework often answers with an envelope and not with
 * its payload: `{ success, result, error }` around the result, a list of
 * content parts (`{ content: [{ type: "text", text }], isError }`) around
 * the text, and a JSON document as that text. A reader of a transcript
 * wants the payload: every response of such an agent starts with the same
 * envelope, and a document inside a string is one line of any length.
 */

type JsonRecord = Record<string, unknown>;

/** Whether a value is a JSON object: not null and not a list. */
export function isRecord(value: unknown): value is JsonRecord {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** Whether a field of an envelope says nothing: absent, null, empty. */
function isEmptyField(value: unknown): boolean {
  if (value === undefined || value === null || value === "") return true;
  if (Array.isArray(value)) return value.length === 0;
  return isRecord(value) && Object.keys(value).length === 0;
}

/**
 * Takes the result out of a `{ success, result, error }` envelope.
 *
 * @param value - A response or a part of one.
 * @returns The `result` when the envelope holds nothing else that says
 *   something (a `success` flag, an empty `error`); the value otherwise.
 */
function unwrapResultEnvelope(value: unknown): unknown {
  if (!isRecord(value) || !("result" in value)) return value;
  const others = Object.entries(value).filter(([key]) => key !== "result");
  const quiet = others.every(
    ([key, field]) =>
      (key === "success" && typeof field === "boolean") || isEmptyField(field),
  );
  return quiet ? value["result"] : value;
}

/**
 * Takes the text out of a list of content parts.
 *
 * @param value - A response or a part of one.
 * @returns The texts of the parts, joined by a line break, when every part
 *   is a text and the other fields of the object are a flag or empty; the
 *   value otherwise.
 */
function unwrapTextContent(value: unknown): unknown {
  if (!isRecord(value) || !Array.isArray(value["content"])) return value;
  const parts = value["content"];
  if (parts.length === 0) return value;
  const texts: string[] = [];
  for (const part of parts) {
    if (!isRecord(part) || part["type"] !== "text") return value;
    if (typeof part["text"] !== "string") return value;
    texts.push(part["text"]);
  }
  const others = Object.entries(value).filter(([key]) => key !== "content");
  const quiet = others.every(
    ([, field]) => typeof field === "boolean" || isEmptyField(field),
  );
  return quiet ? texts.join("\n") : value;
}

/**
 * Reads a text that is a JSON document as that document.
 *
 * @param value - A response or a part of one.
 * @returns The parsed object or list when the value is a string that holds
 *   one; the value otherwise (also a string that holds a number or a word).
 */
function parseJsonText(value: unknown): unknown {
  if (typeof value !== "string") return value;
  const text = value.trim();
  if (!/^[[{]/.test(text)) return value;
  try {
    const parsed: unknown = JSON.parse(text);
    return typeof parsed === "object" && parsed !== null ? parsed : value;
  } catch {
    return value;
  }
}

/**
 * Returns the payload of a tool response: the result without its
 * envelopes, with a JSON document inside a string read as a document.
 *
 * A response that has no such envelope is returned as it is, so the page
 * never hides a field that says something.
 *
 * @param response - The response as it was recorded.
 * @returns What the tool answered.
 */
export function unwrapToolPayload(response: unknown): unknown {
  return parseJsonText(unwrapTextContent(unwrapResultEnvelope(response)));
}

/**
 * Tells whether a response says inside its result that the tool failed.
 *
 * @param response - The response as it was recorded.
 * @returns True when `result.isError` or `result.is_error` is true.
 */
export function reportsNestedError(response: unknown): boolean {
  if (!isRecord(response) || !isRecord(response["result"])) return false;
  const result = response["result"];
  return result["isError"] === true || result["is_error"] === true;
}
