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

import type { Part } from "@a2a-js/sdk";
import { InjectionToken } from "@angular/core";
import {
  type CreateLhaClientOptions,
  createLhaClient,
  type HorizonClient,
} from "../../lib/a2a-client";
import { makeFileBytesPart, makeFileUrlPart } from "../../lib/a2a-part";
import {
  HttpError,
  type ProposedEdit,
  type RootCause,
} from "../../lib/aqua-types";
import type { ChatMessage } from "../../lib/chat-types";
import { endSentence, isTimeoutFailure } from "../../lib/failure";
import { formatNounCount } from "../../lib/formatters";
import { isSafeSameOriginPath } from "../../lib/markdown-renderer";
import { formatSizeLimit } from "../../lib/utils";

export type ChatClientFactory = (
  opts: CreateLhaClientOptions,
) => Promise<HorizonClient>;

/** DI token for constructing the A2A client (overridable in unit tests). */
export const CHAT_CLIENT_FACTORY = new InjectionToken<ChatClientFactory>(
  "CHAT_CLIENT_FACTORY",
  {
    providedIn: "root",
    factory: () => createLhaClient,
  },
);

export const MAX_ATTACHMENT_BYTES = 20 * 1024 * 1024;
export const RECORD_ROOT_CAUSE_TOOL = "record_root_cause";

const SAFE_INLINE_IMAGE_MIMES = new Set([
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/gif",
  "image/avif",
]);

export interface InputAttachment {
  id: string;
  name: string;
  mimeType: string;
  file: File;
  /** Safe `data:image/...;base64,...` URL for inline raster previews, or null. */
  previewUrl: string | null;
}

export interface QueuedMessage {
  text: string;
  attachments: InputAttachment[];
}

export type MarkdownBlockPart =
  | { readonly kind: "markdown"; readonly text: string }
  | { readonly kind: "code"; readonly language: string; readonly code: string };

/**
 * Splits top-level fenced code blocks out of an assistant Markdown string so
 * code blocks can render with full syntax highlighting, line numbers, and a
 * per-block Copy action while surrounding prose renders as Markdown.
 */
export function splitMarkdownCodeBlocks(source: string): MarkdownBlockPart[] {
  if (!source) return [];
  const lines = source.split("\n");
  const parts: MarkdownBlockPart[] = [];
  const mdLines: string[] = [];
  let fenceChar = "";
  let fenceLen = 0;
  let codeLang = "text";
  let codeLines: string[] = [];

  const flushMarkdown = () => {
    const text = mdLines.join("\n").trim();
    if (text) parts.push({ kind: "markdown", text });
    mdLines.length = 0;
  };

  for (const line of lines) {
    if (!fenceChar) {
      const openMatch = /^(`{3,}|~{3,})([^\n]*)$/.exec(line);
      if (openMatch) {
        const marker = openMatch[1] ?? "```";
        const info = (openMatch[2] ?? "").trim();
        // Backtick info strings may not contain backticks (CommonMark spec).
        if (!(marker.startsWith("`") && info.includes("`"))) {
          flushMarkdown();
          fenceChar = marker[0] ?? "`";
          fenceLen = marker.length;
          codeLang = info.split(/\s+/)[0] || "text";
          codeLines = [];
          continue;
        }
      }
      mdLines.push(line);
    } else {
      const closeRe = new RegExp(`^${fenceChar}{${fenceLen},}\\s*$`);
      if (closeRe.test(line)) {
        parts.push({
          kind: "code",
          language: codeLang,
          code: codeLines.join("\n"),
        });
        fenceChar = "";
        fenceLen = 0;
        codeLang = "text";
        codeLines = [];
      } else {
        codeLines.push(line);
      }
    }
  }

  if (fenceChar) {
    // Streamed/unclosed fence: still render cleanly as a code block.
    parts.push({
      kind: "code",
      language: codeLang,
      code: codeLines.join("\n"),
    });
  } else {
    flushMarkdown();
  }

  return parts;
}

function readHttpStatus(err: unknown): number | null {
  if (!err || typeof err !== "object") return null;
  const rec = err as Record<string, unknown>;
  for (const key of ["status", "statusCode"]) {
    const val = rec[key];
    if (typeof val === "number") return val;
  }
  if (rec["cause"]) return readHttpStatus(rec["cause"]);
  return null;
}

/** The message the A2A client gives an error answer that has none. */
const CLIENT_DEFAULT_ERROR_TEXT = "An unexpected error occurred.";

function readTransportErrorText(err: unknown): string | null {
  if (!err || typeof err !== "object") return null;
  const rec = err as Record<string, unknown>;
  const resp = rec["errorResponse"];
  if (resp && typeof resp === "object") {
    const errField = (resp as Record<string, unknown>)["error"];
    if (typeof errField === "string" && errField.trim()) {
      return errField.trim();
    }
    if (errField && typeof errField === "object") {
      const msg = (errField as Record<string, unknown>)["message"];
      if (typeof msg === "string" && msg.trim()) return msg.trim();
    }
  }
  // An error answer with a code the protocol names is thrown as a typed
  // error: it carries the code of its envelope and the message of the
  // server. An answer without a message gets the sentence of the client
  // library, which is not a text of the server.
  if (
    typeof rec["envelopeCode"] === "number" &&
    err instanceof Error &&
    err.message.trim() &&
    err.message.trim() !== CLIENT_DEFAULT_ERROR_TEXT
  ) {
    return err.message.trim();
  }
  // An error answer inside a stream is thrown as the cause of the error
  // that names the stream.
  return readTransportErrorText(rec["cause"]);
}

const PAYLOAD_TOO_LARGE_RE =
  /\b413\b|payload too large|entity too large|request body too large|body too large/i;

/** Returns true when a chat RPC error represents an HTTP 413 size-limit refusal. */
export function isPayloadTooLargeError(err: unknown): boolean {
  if (readHttpStatus(err) === 413) return true;
  const transportText = readTransportErrorText(err);
  if (transportText && PAYLOAD_TOO_LARGE_RE.test(transportText)) return true;
  const message = err instanceof Error ? err.message : String(err ?? "");
  return PAYLOAD_TOO_LARGE_RE.test(message);
}

const SIZE_LIMIT_RE = /limit is\s+(\d+(?:\.\d+)?)\s*(MiB|KiB|bytes?)/i;

/**
 * Reads the size limit that the answer of a refused request names.
 *
 * @param text - The text of the server, such as "Request body too large
 *   (limit is 10 MiB)."
 * @returns The limit in the form of the app ("10 MB"), or null when the
 *   text names none.
 */
function readSizeLimit(text: string | null): string | null {
  const match = text?.match(SIZE_LIMIT_RE);
  if (!match) return null;
  const unit = match[2].toLowerCase();
  const factor = unit === "mib" ? 1024 * 1024 : unit === "kib" ? 1024 : 1;
  const bytes = Number(match[1]) * factor;
  return Number.isFinite(bytes) && bytes > 0 ? formatSizeLimit(bytes) : null;
}

/**
 * Formats the failure line of a message that the server refused as too
 * large (HTTP 413). The sentence holds for a message with and without
 * files, and names the limit when the answer of the server does.
 *
 * @param err - The error of the chat request.
 * @returns The sentence, such as "Couldn't send the message: it is over
 *   the size limit of 10 MB. Shorten it or remove a file, then send it
 *   again."
 */
export function formatTooLargeFailure(err: unknown): string {
  const limit = readSizeLimit(readTransportErrorText(err));
  const cause =
    limit === null
      ? "it is over the size limit"
      : `it is over the size limit of ${limit}`;
  return `Couldn't send the message: ${cause}. Shorten it or remove a file, then send it again.`;
}

/** The cause of a failed chat request, as a sentence that follows a
 *  lead-in. A message of the server is the cause as it is; a failure without
 *  one carries a text of the transport, which says nothing to a reader: it
 *  is a client that gave up waiting or a server that was not reached. */
export function describeChatFailureCause(err: unknown): string {
  const text = readTransportErrorText(err);
  if (!text) {
    return isTimeoutFailure(err)
      ? "AQuA did not respond in time."
      : "couldn't reach AQuA.";
  }
  return endSentence(text);
}

/**
 * Builds the error that the failed-read block describes for a chat whose
 * messages could not be read. A message of the server stays the cause; a
 * failure without one is a failed request, which the block words as
 * `couldn't reach AQuA.` with the text of the transport under "Technical
 * details".
 *
 * Args:
 *   err: The error a chat read threw.
 *
 * Returns:
 *   An error that `describeFailure` words as the other failed reads.
 */
export function buildChatReadFailure(err: unknown): unknown {
  const text = readTransportErrorText(err);
  if (text) return new Error(text);
  if (isTimeoutFailure(err)) return err;
  return new HttpError(err instanceof Error ? err.message : String(err), 0);
}

interface RejectedEdit {
  path: string;
  start_line: number;
  end_line: number;
  reason: string;
}

export interface RecordRootCausePayload {
  recorded?: boolean;
  root_cause_id?: string;
  record?: RootCause | null;
  edits_recorded?: number;
  anchored?: ProposedEdit[];
  rejected?: RejectedEdit[];
  warnings?: string[];
  error?: string;
}

export interface StarterPrompt {
  label: string;
  icon: string;
}

export const STARTER_PROMPTS: readonly StarterPrompt[] = [
  { label: "Start an investigation now", icon: "play_arrow" },
  { label: "What are the worst insights right now?", icon: "lightbulb" },
  { label: "Start a custom investigation", icon: "play_arrow" },
  { label: "Do any open insights have the same defect?", icon: "merge" },
  {
    label: "Which insights are not diagnosed yet?",
    icon: "lightbulb",
  },
  { label: "What changed since the last investigation?", icon: "science" },
];

/**
 * Counts the diagnoses that `record_root_cause` stored in a chat.
 *
 * @param messages - The messages of the chat.
 * @returns The calls of the tool that answered that they recorded.
 */
export function countRecordedRootCauses(
  messages: readonly ChatMessage[],
): number {
  return messages
    .flatMap((message) => message.segments)
    .filter(
      (segment) =>
        segment.kind === "tool" &&
        segment.name === RECORD_ROOT_CAUSE_TOOL &&
        (segment.result as RecordRootCausePayload | null | undefined)
          ?.recorded === true,
    ).length;
}

/** Formats a summary preview for `record_root_cause` tool chips. */
export function formatRootCausePreview(
  args: Record<string, unknown> | null,
): string {
  const edits = Array.isArray(args?.["edits"])
    ? (args["edits"] as ProposedEdit[])
    : [];
  if (edits.length === 0) return "0 changes";
  const paths = [...new Set(edits.map((e) => e?.path).filter(Boolean))];
  const where =
    paths.length === 1 ? paths[0] : formatNounCount(paths.length, "file");
  return `${formatNounCount(edits.length, "change")} · ${where}`;
}

/** Reads a File as a raw base64 string without the `data:...;base64,` prefix. */
export function fileToBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    // The message is the cause a reader gets after "Couldn't read the
    // attachment"; the text of the browser says nothing to a reader.
    const fail = (): void =>
      reject(
        new Error("the browser couldn't open the file", {
          cause: reader.error,
        }),
      );
    reader.onerror = fail;
    reader.onload = () => {
      const result = reader.result;
      if (typeof result !== "string") {
        fail();
        return;
      }
      const comma = result.indexOf(",");
      resolve(comma >= 0 ? result.slice(comma + 1) : result);
    };
    reader.readAsDataURL(file);
  });
}

/** Reads a safe raster image File into a `data:` URL for inline preview. */
export async function buildSafeImagePreview(
  file: File,
  mimeType: string,
): Promise<string | null> {
  if (!SAFE_INLINE_IMAGE_MIMES.has(mimeType.toLowerCase())) return null;
  try {
    const b64 = await fileToBase64(file);
    return `data:${mimeType};base64,${b64}`;
  } catch {
    return null;
  }
}

/** Builds an Angular-safe inline image URL from an A2A file segment, or null.
 *  Allows inline bytes (`data:`) or same-origin relative paths only. */
export function buildSafeFileImageSrc(file: {
  bytes?: string;
  uri?: string;
  mimeType?: string;
}): string | null {
  const mime = (file.mimeType ?? "").toLowerCase();
  if (!SAFE_INLINE_IMAGE_MIMES.has(mime)) return null;
  if (file.bytes) {
    return `data:${mime};base64,${file.bytes}`;
  }
  // The test of a Markdown link: a browser reads "/\host" as "//host".
  if (file.uri && isSafeSameOriginPath(file.uri)) {
    return file.uri;
  }
  return null;
}

/** Converts a stored chat file segment back into an A2A `Part` for resend. */
export function fileSegmentToPart(file: {
  bytes?: string;
  uri?: string;
  mimeType?: string;
  name?: string;
}): Part | null {
  if (file.bytes) {
    return makeFileBytesPart(file.bytes, {
      filename: file.name,
      mediaType: file.mimeType,
    });
  }
  if (file.uri) {
    return makeFileUrlPart(file.uri, {
      filename: file.name,
      mediaType: file.mimeType,
    });
  }
  return null;
}
