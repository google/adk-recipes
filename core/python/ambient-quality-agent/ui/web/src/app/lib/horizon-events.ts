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

// Helpers to extract user-visible content from A2A stream events.
//
// A StreamResponse carries { payload: { $case, value } } where $case is
// "task" | "message" | "statusUpdate" | "artifactUpdate". Parts use a
// content.$case tagged union ("text" | "raw" | "url" | "data"). All reads go
// through the shared codec in ./a2a-part.

import type { Part } from "@a2a-js/sdk";
import { TaskState } from "@a2a-js/sdk";
import {
  dataPartDict,
  dataPartValue,
  fileBytes,
  fileUrl,
  isDataPart,
  isFilePart,
  isTextPart,
  isUserRole,
  partFilename,
  partMediaType,
  partText,
  streamCase,
  streamValue,
} from "./a2a-part";
import { endSentence } from "./failure";
import { isRecord } from "./tool-response";

export interface ExtractedText {
  kind: "text";
  text: string;
}

export interface ExtractedData {
  kind: "data";
  mime: string | undefined;
  data: unknown;
}

export interface ExtractedTool {
  kind: "tool";
  callId: string | null;
  name: string;
  args: Record<string, unknown> | null;
}

// ADK emits function_response after a tool completes. We pair it with the
// matching function_call (by callId) in chat-segments so the tool row can
// reveal its output when expanded.
export interface ExtractedToolResult {
  kind: "tool_result";
  callId: string | null;
  name: string;
  result: unknown;
}

// The clarify tool and ADK's framework-synthesized
// `adk_request_confirmation` carrying a clarify originalCall both collapse
// to this shape: a question, an optional finite set of choices, and the
// function_call_id needed for the continuation message.
export interface ExtractedClarify {
  kind: "clarify";
  callId: string | null;
  question: string;
  choices: string[];
}

// ADK's framework-synthesized confirmation for any non-clarify tool the agent
// wants to run with user approval (e.g. terminal). The hint is the prompt;
// originalCall lets the UI describe what's about to happen.
export interface ExtractedConfirmation {
  kind: "confirmation";
  callId: string | null;
  hint: string;
  originalCall: { name: string; args: Record<string, unknown> | null } | null;
  payload: Record<string, unknown> | null;
}

// The user's approve/decline/answer echo for a clarify/confirmation prompt,
// replayed from history as the adk_request_confirmation function_response. It
// carries the resolved ToolConfirmation so the matching card can re-render in
// its answered state instead of showing live (and now-stale) controls.
export interface ExtractedHitlResult {
  kind: "hitl_result";
  callId: string | null;
  confirmed: boolean;
  text: string | null;
}

export interface ExtractedFile {
  kind: "file";
  // A2A FilePart carries either inline base64 bytes or a URI; mimeType and
  // name are optional. We normalize to whichever the part provided.
  file: {
    bytes?: string;
    uri?: string;
    mimeType?: string;
    name?: string;
  };
}

export type Extracted =
  | ExtractedText
  | ExtractedData
  | ExtractedTool
  | ExtractedToolResult
  | ExtractedClarify
  | ExtractedConfirmation
  | ExtractedHitlResult
  | ExtractedFile;

/** The name of a tool call that carries none, in every view of a call. */
const UNNAMED_TOOL = "unnamed tool";

// Special tool names that get a card of their own in place of the tool
// panel of a message.
const CLARIFY_TOOL_NAME = "clarify";
const CONFIRMATION_TOOL_NAME = "adk_request_confirmation";

// Coerces an unknown shape into a finite string[] for clarify choices. Tolerant
// of missing/empty input — the renderer falls back to a free-form textarea.
function _toChoices(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  return raw.filter((x): x is string => typeof x === "string");
}

function _toRecord(raw: unknown): Record<string, unknown> | null {
  return isRecord(raw) ? raw : null;
}

// ADK serializes a resolved ToolConfirmation either directly ({confirmed,
// payload, hint}) or wrapped by the client as {response: jsonString}. Unwrap
// both into the {confirmed, text} the resolved card needs. `text` is the chosen
// choice / typed answer (null for a bare approve/decline).
function _parseHitlResponse(
  response: unknown,
): { confirmed: boolean; text: string | null } | null {
  let rec = _toRecord(response);
  if (!rec) return null;
  if (typeof rec["response"] === "string" && Object.keys(rec).length === 1) {
    try {
      rec = _toRecord(JSON.parse(rec["response"]));
    } catch {
      return null;
    }
    if (!rec) return null;
  }
  if (typeof rec["confirmed"] !== "boolean") return null;
  return {
    confirmed: rec["confirmed"],
    text: readAnswerText(_toRecord(rec["payload"])),
  };
}

/** Reads what the user answered from the payload of a resolved confirmation.
 *
 * @param payload The payload of the confirmation, or nothing.
 * @returns The chosen choice or the typed answer; null for a bare approve or
 *   decline.
 */
export function readAnswerText(
  payload: Record<string, unknown> | null | undefined,
): string | null {
  return (
    (typeof payload?.["choice"] === "string" && payload["choice"]) ||
    (typeof payload?.["answer"] === "string" && payload["answer"]) ||
    null
  );
}

function _mapClarifyArgs(
  callId: string | null,
  args: Record<string, unknown> | null,
): ExtractedClarify | null {
  const question =
    typeof args?.["question"] === "string" ? args["question"] : null;
  if (!question) return null;
  return {
    kind: "clarify",
    callId,
    question,
    choices: _toChoices(args?.["choices"]),
  };
}

function _mapAdkConfirmation(
  callId: string | null,
  args: Record<string, unknown> | null,
): ExtractedClarify | ExtractedConfirmation | null {
  const original = _toRecord(args?.["originalFunctionCall"]);
  const confirmation = _toRecord(args?.["toolConfirmation"]);
  // Confirmations wrapping a clarify call collapse to the clarify UI — the
  // user picks a choice and we send the continuation. Keep the OUTER callId
  // because that's the function_call the agent is awaiting a response for.
  if (original?.["name"] === CLARIFY_TOOL_NAME) {
    const innerArgs = _toRecord(original["args"]);
    const fromArgs = _mapClarifyArgs(callId, innerArgs);
    if (fromArgs) return fromArgs;
    // Some flows pass question/choices on the confirmation payload, not on
    // the inner args. Fall back to that shape.
    const payload = _toRecord(confirmation?.["payload"]);
    return _mapClarifyArgs(callId, payload);
  }
  const hint =
    typeof confirmation?.["hint"] === "string" ? confirmation["hint"] : "";
  return {
    kind: "confirmation",
    callId,
    hint,
    originalCall: original
      ? {
          name:
            typeof original["name"] === "string"
              ? original["name"]
              : UNNAMED_TOOL,
          args: _toRecord(original["args"]),
        }
      : null,
    payload: _toRecord(confirmation?.["payload"]),
  };
}

// Extract the 1.0 Part[] from a StreamResponse (via streamCase/streamValue) or
// from a raw Task/Message object. The raw-object branches are unreachable
// from the live stream: the chat page needs them when it reads a task again
// (`renderTaskFallback`), which calls extractParts(task) and
// extractParts(msg) on SDK objects that have no payload wrapper.
function readEventParts(event: unknown): Part[] {
  const sc = streamCase(event);
  if (sc) {
    const sv = streamValue(event) as Record<string, unknown> | null;
    if (!sv) return [];

    if (sc === "message") {
      const msg = sv as { role?: unknown; parts?: Part[] };
      if (isUserRole(msg.role)) return [];
      return msg.parts ?? [];
    }

    if (sc === "task") {
      const artifacts = sv["artifacts"] as
        | Array<{ parts?: Part[] }>
        | undefined;
      return artifacts?.flatMap((a) => a.parts ?? []) ?? [];
    }

    // TaskStatusUpdateEvent — the first submitted event echoes the user's input
    // as state=submitted with role=user; skip those so they don't get merged
    // into the assistant bubble.
    if (sc === "statusUpdate") {
      const status = sv["status"] as
        | { message?: { role?: unknown; parts?: Part[] } }
        | undefined;
      if (isUserRole(status?.message?.role)) return [];
      // The message of a failed task is its error, not a part of the reply.
      if (readTaskFailureText(sv["status"]) !== null) return [];
      return status?.message?.parts ?? [];
    }

    // TaskArtifactUpdateEvent — the model's streamed text and files both arrive
    // here. Tool calls are surfaced onto status-update messages, so
    // artifact-updates carry text/files only.
    if (sc === "artifactUpdate") {
      const artifact = sv["artifact"] as { parts?: Part[] } | undefined;
      return artifact?.parts ?? [];
    }

    return [];
  }

  // Raw Task object (from client.getTask() — no StreamResponse payload wrapper).
  // Read artifacts the same way the "task" stream case does.
  if (event && typeof event === "object") {
    const e = event as Record<string, unknown>;
    if (Array.isArray(e["artifacts"])) {
      return (e["artifacts"] as Array<{ parts?: Part[] }>).flatMap(
        (a) => a.parts ?? [],
      );
    }
    // Raw Message object (from task.history iteration).
    if (Array.isArray(e["parts"])) {
      if (isUserRole((e as { role?: unknown }).role)) return [];
      return e["parts"] as Part[];
    }
  }

  return [];
}

// Per-part conversion shared between live-stream extraction and Task
// history replay. Exported so replay can call it directly without going through
// readEventParts (which deduplicates user-echo events that replay needs to keep).
// Input is an SDK Part (content.$case tagged union); all reads go through
// the codec in ./a2a-part.
export function mapPart(p: Part): Extracted | null {
  if (isTextPart(p)) {
    const text = partText(p);
    if (text === null) return null;
    return { kind: "text", text };
  }

  if (isFilePart(p)) {
    const bytes = fileBytes(p) ?? undefined;
    const uri = fileUrl(p) ?? undefined;
    if (!bytes && !uri) return null;
    return {
      kind: "file",
      file: {
        bytes,
        uri,
        mimeType: partMediaType(p) || undefined,
        name: partFilename(p) || undefined,
      },
    };
  }

  if (isDataPart(p)) {
    const adkType = p.metadata?.["adk_type"] as string | undefined;
    if (adkType === "function_call") {
      const d = (dataPartDict(p) ?? {}) as {
        id?: string;
        name?: string;
        args?: Record<string, unknown>;
      };
      const callId = typeof d.id === "string" ? d.id : null;
      const args = d.args ?? null;
      const name = d.name;
      if (name === CLARIFY_TOOL_NAME) {
        // Suppress the model's raw clarify function_call. ADK pairs it with a
        // synthesized adk_request_confirmation that gets a fresh callId and is
        // the only id ADK matches the user's answer against — that event is
        // what renders the interactive card. This one has a callId that
        // cannot resume the agent, so it gives no card.
        if (_mapClarifyArgs(callId, args)) return null;
        // Malformed clarify (no question): fall through to a generic tool row.
      }
      if (name === CONFIRMATION_TOOL_NAME) {
        const confirm = _mapAdkConfirmation(callId, args);
        if (confirm) return confirm;
      }
      return {
        kind: "tool",
        callId,
        name: name?.trim() || UNNAMED_TOOL,
        args,
      };
    }
    if (adkType === "function_response") {
      const d = (dataPartDict(p) ?? {}) as {
        id?: string;
        name?: string;
        response?: unknown;
      };
      const name = d.name;
      // The adk_request_confirmation response is the user's approve/decline/
      // answer echo. It never joins the visible tool log; instead it resolves
      // the matching card to its answered state (live + replay).
      if (name === CONFIRMATION_TOOL_NAME) {
        const resolved = _parseHitlResponse(d.response);
        if (!resolved) return null;
        return {
          kind: "hitl_result",
          callId: typeof d.id === "string" ? d.id : null,
          confirmed: resolved.confirmed,
          text: resolved.text,
        };
      }
      return {
        kind: "tool_result",
        callId: typeof d.id === "string" ? d.id : null,
        name: (typeof name === "string" && name.trim()) || UNNAMED_TOOL,
        result: d.response,
      };
    }
    const mime = p.metadata?.["mimeType"] as string | undefined;
    return { kind: "data", mime, data: dataPartValue(p) };
  }

  return null;
}

/** Converts parts and leaves out the ones that show nothing.
 *
 * @param parts The parts of a message or of an artifact.
 * @returns What each part shows, in the order of the parts.
 */
export function mapParts(parts: readonly Part[]): Extracted[] {
  return parts.map(mapPart).filter((x): x is Extracted => x !== null);
}

export function extractParts(event: unknown): Extracted[] {
  return mapParts(readEventParts(event));
}

// A stream ends on these. INPUT_REQUIRED/AUTH_REQUIRED are interruptions rather
// than completions, but the turn is over until the user answers, so the client
// must stop reading or `busy` never clears.
// COMPLETED=3, FAILED=4, CANCELED=5, REJECTED=7.
const TERMINAL_STATES: ReadonlySet<unknown> = new Set([
  TaskState.TASK_STATE_COMPLETED,
  TaskState.TASK_STATE_FAILED,
  TaskState.TASK_STATE_CANCELED,
  TaskState.TASK_STATE_REJECTED,
  TaskState.TASK_STATE_INPUT_REQUIRED,
  TaskState.TASK_STATE_AUTH_REQUIRED,
]);

function _isTerminalState(state: unknown): boolean {
  return TERMINAL_STATES.has(state);
}

/**
 * Reads the error of a task that ended as failed or rejected. Such a task
 * carries its error as the text of its status message.
 *
 * Args:
 *   status: The status of a task or of a status update.
 *
 * Returns:
 *   Null for a status in any other state; else the text of the status
 *   message, which is empty when the server gave none.
 */
export function readTaskFailureText(status: unknown): string | null {
  if (!status || typeof status !== "object") return null;
  const { state, message } = status as {
    state?: unknown;
    message?: { parts?: Part[] };
  };
  if (
    state !== TaskState.TASK_STATE_FAILED &&
    state !== TaskState.TASK_STATE_REJECTED
  ) {
    return null;
  }
  return mapParts(message?.parts ?? [])
    .map((part) => (part.kind === "text" ? part.text : ""))
    .join("")
    .trim();
}

/**
 * Reads the error of the failed task that a stream event ends with.
 *
 * Args:
 *   event: An event of a reply stream.
 *
 * Returns:
 *   Null for an event that does not end a task as failed or rejected; else
 *   the text of the error, which is empty when the server gave none.
 */
export function extractTaskFailure(event: unknown): string | null {
  const sc = streamCase(event);
  if (sc !== "statusUpdate" && sc !== "task") return null;
  const sv = streamValue(event) as Record<string, unknown> | null;
  return readTaskFailureText(sv?.["status"]);
}

/**
 * Builds the id of the failure line of a task, the same for the live
 * stream and for the stored task, so that the two copies merge into one.
 *
 * Args:
 *   taskId: The id of the failed task.
 *
 * Returns:
 *   The id of the message that holds the line.
 */
export function buildReplyFailureId(taskId: string): string {
  return `${taskId}:failed`;
}

/**
 * Words a reply that failed as the line that stands in the transcript. An
 * error without a text of the server reads as a request that failed.
 *
 * Args:
 *   text: The text of the error, or an empty string.
 *
 * Returns:
 *   The sentence, with its period.
 */
export function formatReplyFailure(text: string): string {
  const cause = text.trim() || "couldn't reach AQuA";
  return `Couldn't get the reply: ${endSentence(cause)}`;
}

export function isFinal(event: unknown): boolean {
  const sc = streamCase(event);
  if (!sc) return false;
  if (sc === "message") return true;
  const sv = streamValue(event) as Record<string, unknown> | null;
  if (!sv) return false;
  if (sc === "statusUpdate" || sc === "task") {
    const state = (sv["status"] as { state?: TaskState } | undefined)?.state;
    return _isTerminalState(state);
  }
  return false;
}

// The A2A task id an event belongs to. Used to record which tasks the live
// stream drove so resubscribe never re-attaches to one of them.
export function extractTaskId(event: unknown): string | null {
  const sc = streamCase(event);
  if (sc) {
    const sv = streamValue(event) as Record<string, unknown> | null;
    if (!sv) return null;
    // Task events carry the id as `id`; all others carry `taskId`.
    if (sc === "task") return typeof sv["id"] === "string" ? sv["id"] : null;
    return typeof sv["taskId"] === "string" ? sv["taskId"] : null;
  }
  // Fallback for raw Task/Message objects (no payload wrapper).
  if (!event || typeof event !== "object") return null;
  const e = event as Record<string, unknown>;
  if (typeof e["taskId"] === "string") return e["taskId"];
  // Only read a bare `id` off something task-shaped. A wrong id here would feed
  // the resubscribe-suppression set and let it re-attach to a live task.
  const taskish = "status" in e || "artifacts" in e;
  if (taskish && typeof e["id"] === "string") return e["id"];
  return null;
}
