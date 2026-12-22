/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import type {
  ConversationPart,
  ConversationToolCall,
  TrajectoryBundle,
} from "./aqua-types";
import { reportsNestedError } from "./tool-response";

/** A file attached to a message in a stored trajectory. */
export interface ConversationFile {
  mimeType: string | null;
  /** `gs://` URI of a stored file, local path in standalone mode, or the
   * original URI from telemetry. */
  uri: string | null;
}

export interface TextItem {
  kind: "text";
  turnIndex: number;
  author: string | null;
  /** Empty when the message contains only files. */
  text: string;
  /** Attached files, rendered after `text` regardless of part order. */
  files?: ConversationFile[];
  /** Time of the first event of the bubble, where the trajectory records it. */
  eventTime?: string;
  /** True for the model's reasoning, which is kept apart from its answer. */
  thought?: true;
}

export interface ToolGroupItem {
  kind: "toolGroup";
  turnIndex: number;
  calls: ConversationToolCall[];
  /** Who made the calls: a group holds the calls of one author. */
  author?: string | null;
}

/** A turn that produced no text, file, or tool call. This represents
 * `empty_final_response` (one of AQuA's built-in metrics), where an earlier
 * tool call failed and the final turn returned nothing. Distinguished from a
 * function-call event with empty text because that turn also records a tool
 * call. */
export interface EmptyResponseItem {
  kind: "emptyResponse";
  turnIndex: number;
  author: string | null;
  /** Time of the empty event, where the trajectory records it. */
  eventTime?: string;
}

export type TimelineItem = TextItem | ToolGroupItem | EmptyResponseItem;

/** The id a call and its response are matched on, falling back to the tool
 * name: `id` is optional in the SDK's part, and a turn that called one tool
 * once is still unambiguous without it. */
function pairingKey(
  part: NonNullable<ConversationPart["function_call" | "function_response"]>,
  index: number,
): string {
  return part.id || part.name || `#${index}`;
}

function isNonEmptyErrorField(value: unknown): boolean {
  if (value === null || value === undefined || value === false) return false;
  if (typeof value === "string") return value.trim().length > 0;
  if (Array.isArray(value)) return value.length > 0;
  if (typeof value === "object") return Object.keys(value).length > 0;
  return true;
}

/** Whether a tool's reply reports a failure.
 *
 * A non-empty `error`, `errors`, `error_code`, or `errorCode` field,
 * `is_error` / `isError` true, or `success` false. An explicit `error: null`
 * / `error: ""` on a successful response is not a failure. A tool whose
 * framework wraps the answer says the same one level down, in its `result`
 * (`{ success: true, result: { isError: true } }`): that is a failure too. */
function reportsError(response: unknown): boolean {
  if (typeof response !== "object" || response === null) return false;
  const record = response as Record<string, unknown>;
  if (
    record["is_error"] === true ||
    record["isError"] === true ||
    record["success"] === false ||
    reportsNestedError(response)
  ) {
    return true;
  }
  return (
    isNonEmptyErrorField(record["error"]) ||
    isNonEmptyErrorField(record["errors"]) ||
    isNonEmptyErrorField(record["error_code"]) ||
    isNonEmptyErrorField(record["errorCode"])
  );
}

/**
 * Converts a `TrajectoryBundle`'s steps into an ordered timeline, grouping
 * consecutive tool calls within each step.
 *
 * Walks `steps`, then each step's `events`, then each event's `parts` in
 * chronological order so tool calls appear at the position they were invoked.
 *
 * Because a single ADK turn includes both the user's prompt and the agent's
 * reply under the same `turn_index` with different `author`s, consecutive text
 * and file parts merge into one bubble only while `author` remains the same.
 * A run of tool calls likewise ends when another author calls a tool, and the
 * model's reasoning (`thought` parts) stays in a bubble of its own.
 *
 * A tool call carries the author and the time of the event that made it; the
 * event of its response gives them only to a response whose call is missing.
 *
 * @param convo - Stored trajectory bundle to convert.
 * @returns Timeline items in chronological order.
 */
export function timelineOf(convo: TrajectoryBundle): TimelineItem[] {
  const items: TimelineItem[] = [];

  for (const [position, turn] of (convo.steps ?? []).entries()) {
    const turnIndex = turn.turn_index ?? position;
    // Pairing spans the whole turn, so a response that arrives after the group
    // it belongs to has already been emitted still lands on its own call --
    // the entries are mutated in place, wherever they are by then.
    const byKey = new Map<string, ConversationToolCall>();
    let pending: ConversationToolCall[] = [];
    const before = items.length;
    let emptyAuthor: string | null | undefined;
    let emptyTime: string | null = null;

    /** Close the run of tool calls, so what follows renders after them. */
    const flush = () => {
      if (pending.length === 0) return;
      items.push({
        kind: "toolGroup",
        turnIndex,
        calls: pending,
        author: pending[0]?.author ?? null,
      });
      pending = [];
    };

    /**
     * Adds a call to the open run, closing the run first when another author
     * made the calls in it.
     *
     * @param call - The call to add.
     */
    const pushCall = (call: ConversationToolCall) => {
      if (pending.length > 0 && pending[0]?.author !== call.author) flush();
      pending.push(call);
    };

    /**
     * Flushes pending tool calls and returns the current turn's last bubble if
     * it belongs to `author` and is of the same kind, or appends a new empty
     * bubble.
     *
     * @param author - Author of the text or file part.
     * @param time - Time of the event that holds the part.
     * @param thought - Whether the part is the model's reasoning.
     * @returns Target bubble for the part.
     */
    const resolveBubble = (
      author: string | null,
      time: string | null,
      thought = false,
    ): TextItem => {
      flush();
      const last = items.at(-1);
      if (
        last?.kind === "text" &&
        last.turnIndex === turnIndex &&
        last.author === author &&
        Boolean(last.thought) === thought
      ) {
        return last;
      }
      const bubble: TextItem = { kind: "text", turnIndex, author, text: "" };
      if (time) bubble.eventTime = time;
      if (thought) bubble.thought = true;
      items.push(bubble);
      return bubble;
    };

    for (const event of turn.events ?? []) {
      const author = event.author ?? null;
      const time = event.event_time ?? null;
      for (const [index, part] of (event.content?.parts ?? []).entries()) {
        if (part.function_call) {
          const call: ConversationToolCall = {
            callId: part.function_call.id ?? null,
            turnIndex,
            toolName: part.function_call.name ?? null,
            args: part.function_call.args,
            response: undefined,
            isError: false,
            author,
            eventTime: time,
          };
          byKey.set(pairingKey(part.function_call, index), call);
          pushCall(call);
          continue;
        }
        if (part.function_response) {
          const key = pairingKey(part.function_response, index);
          const response = part.function_response.response;
          const call = byKey.get(key);
          if (call) {
            call.response = response;
            call.isError = reportsError(response);
          } else {
            // A reply whose call is missing: a truncated copy can lose the
            // event that made it. Shown with no arguments rather than dropped.
            const orphan: ConversationToolCall = {
              callId: part.function_response.id ?? null,
              turnIndex,
              toolName: part.function_response.name ?? null,
              args: undefined,
              response,
              isError: reportsError(response),
              author,
              eventTime: time,
            };
            byKey.set(key, orphan);
            pushCall(orphan);
          }
          continue;
        }
        if (part.file_data) {
          const bubble = resolveBubble(author, time);
          bubble.files ??= [];
          bubble.files.push({
            mimeType: part.file_data.mime_type ?? null,
            uri: part.file_data.file_uri ?? null,
          });
          continue;
        }
        if (part.text) {
          const bubble = resolveBubble(author, time, part.thought === true);
          // Avoid a leading newline when `bubble` was just created or opened by a file.
          bubble.text = bubble.text
            ? `${bubble.text}\n${part.text}`
            : part.text;
        } else if (part.text === "" && author !== "user") {
          emptyAuthor = author;
          emptyTime = time;
        }
      }
    }
    flush();

    // Emit an empty-response item when the model produced no text, file, or
    // tool call in the turn. The user's prompt shares the turn, so it does
    // not count as the model's output.
    const answered = items
      .slice(before)
      .some((item) => item.kind !== "text" || item.author !== "user");
    if (!answered && emptyAuthor !== undefined) {
      const empty: EmptyResponseItem = {
        kind: "emptyResponse",
        turnIndex,
        author: emptyAuthor,
      };
      if (emptyTime) empty.eventTime = emptyTime;
      items.push(empty);
    }
  }

  return items;
}
